package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/audit"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
	"ngame/pkg/metrics"
)

const (
	// defaultOperator 是静态 X-Admin-Token 鉴权下的统一操作人标识；RBAC 上线后再记录真实管理员。
	defaultOperator = "admin_token"
	// auditResultSuccess / auditResultFailed 是审计结果枚举。
	auditResultSuccess = "success"
	auditResultFailed  = "failed"
	// auditWriteTimeout 限制审计落库耗时；使用脱离请求取消的上下文避免业务超时后丢失审计。
	auditWriteTimeout = 2 * time.Second
)

// ListAuditLogs 按动作、目标与主键游标倒序查询审计日志。
func (s *Service) ListAuditLogs(ctx context.Context, req *adminv1.ListAuditLogsRequest) (*adminv1.ListAuditLogsReply, error) {
	if req.GetBeforeId() < 0 || req.GetTargetId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "before_id and target_id must be non-negative")
	}
	limit := normalizeLimit(req.GetLimit())
	rows, err := s.repo.ListAudit(ctx, repo.AuditFilter{
		Action:     strings.TrimSpace(req.GetAction()),
		TargetType: strings.TrimSpace(req.GetTargetType()),
		TargetID:   req.GetTargetId(),
		BeforeID:   req.GetBeforeId(),
		// 多取一条用于判断是否还有下一页，避免额外 COUNT 查询。
		Limit: limit + 1,
	})
	if err != nil {
		s.logger.Error("list admin audit logs", zap.Error(err))
		return nil, status.Error(codes.Internal, "list audit logs failed")
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	reply := &adminv1.ListAuditLogsReply{
		Entries:      make([]*adminv1.AuditLogEntry, 0, len(rows)),
		HasMore:      hasMore,
		NextBeforeId: 0,
	}
	for _, r := range rows {
		reply.Entries = append(reply.Entries, &adminv1.AuditLogEntry{
			Id:           r.ID,
			Action:       r.Action,
			TargetType:   r.TargetType,
			TargetId:     r.TargetID,
			Operator:     r.Operator,
			ParamsJson:   r.ParamsJSON,
			Result:       r.Result,
			ErrorMessage: r.ErrorMessage,
			ClientIp:     r.ClientIP,
			RequestId:    r.RequestID,
			CreatedAt:    unixOrZero(r.CreatedAt),
		})
	}
	if len(rows) > 0 {
		reply.NextBeforeId = rows[len(rows)-1].ID
	}
	return reply, nil
}

// RecordAudit 接收网关既有管理端写操作上报的审计记录并落库。
//
// 参数统一在此脱敏与截断；写入失败返回 Internal 由网关记录日志，不影响已完成的业务结果。
func (s *Service) RecordAudit(ctx context.Context, req *adminv1.RecordAuditRequest) (*adminv1.RecordAuditReply, error) {
	action := strings.TrimSpace(req.GetAction())
	if action == "" {
		return nil, status.Error(codes.InvalidArgument, "action required")
	}
	entry := s.newAuditLog(
		req.GetOperator(), req.GetClientIp(), req.GetRequestId(),
		action, req.GetTargetType(), req.GetTargetId(),
		req.GetParamsJson(), req.GetResult(), req.GetErrorMessage(),
	)
	metrics.AdminActionsTotal.WithLabelValues(entry.Action, entry.Result).Inc()
	if err := s.persistAudit(ctx, entry); err != nil {
		return nil, status.Error(codes.Internal, "write audit log failed")
	}
	return &adminv1.RecordAuditReply{Id: entry.ID}, nil
}

// recordAction 为 GM 写操作统一打点并同步写审计；审计失败只影响可观测性，不改变业务返回。
func (s *Service) recordAction(ctx context.Context, meta *adminv1.AuditMeta, action, targetType string,
	targetID int64, params any, opErr error) {
	result := auditResultSuccess
	errMsg := ""
	if opErr != nil {
		result = auditResultFailed
		errMsg = opErr.Error()
	}
	metrics.AdminActionsTotal.WithLabelValues(action, result).Inc()

	paramsJSON := "{}"
	if params != nil {
		if raw, err := json.Marshal(params); err == nil {
			paramsJSON = string(raw)
		}
	}
	entry := s.newAuditLog(
		auditMetaOperator(meta), auditMetaClientIP(meta), auditMetaRequestID(meta),
		action, targetType, targetID, paramsJSON, result, errMsg,
	)
	if err := s.persistAudit(ctx, entry); err != nil {
		s.logger.Error("record admin action audit failed",
			zap.String("action", action),
			zap.Int64("target_id", targetID),
			zap.Error(err))
	}
}

// newAuditLog 规范化审计字段并做参数脱敏/截断。
func (s *Service) newAuditLog(operator, clientIP, requestID, action, targetType string,
	targetID int64, paramsJSON, result, errMsg string) *model.AuditLog {
	operator = strings.TrimSpace(operator)
	if operator == "" {
		operator = defaultOperator
	}
	result = normalizeAuditResult(result)
	if targetID < 0 {
		targetID = 0
	}
	return &model.AuditLog{
		Action:       audit.Truncate(strings.TrimSpace(action), 64),
		TargetType:   audit.Truncate(strings.TrimSpace(targetType), 32),
		TargetID:     targetID,
		Operator:     audit.Truncate(operator, 64),
		ParamsJSON:   audit.SanitizeParams(paramsJSON),
		Result:       result,
		ErrorMessage: audit.Truncate(errMsg, 255),
		ClientIP:     audit.Truncate(strings.TrimSpace(clientIP), 64),
		RequestID:    audit.Truncate(strings.TrimSpace(requestID), 64),
		CreatedAt:    time.Now(),
	}
}

// persistAudit 追加写入审计日志；使用脱离请求取消的短超时上下文提高审计落库成功率。
func (s *Service) persistAudit(ctx context.Context, entry *model.AuditLog) error {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if err := s.repo.InsertAudit(auditCtx, entry); err != nil {
		metrics.AdminAuditWriteFailuresTotal.Inc()
		s.logger.Error("persist admin audit failed",
			zap.String("action", entry.Action),
			zap.String("result", entry.Result),
			zap.Int64("target_id", entry.TargetID),
			zap.Error(err))
		return err
	}
	return nil
}

// normalizeAuditResult 仅接受 success/failed，未知值按 failed 记录便于告警。
func normalizeAuditResult(result string) string {
	switch strings.ToLower(strings.TrimSpace(result)) {
	case "", auditResultSuccess:
		return auditResultSuccess
	default:
		return auditResultFailed
	}
}

// auditMetaOperator 从请求审计上下文提取操作人；静态 token 场景默认 admin_token。
func auditMetaOperator(meta *adminv1.AuditMeta) string {
	if meta != nil && strings.TrimSpace(meta.GetOperator()) != "" {
		return strings.TrimSpace(meta.GetOperator())
	}
	return defaultOperator
}

// auditMetaClientIP 提取客户端 IP。
func auditMetaClientIP(meta *adminv1.AuditMeta) string {
	if meta == nil {
		return ""
	}
	return strings.TrimSpace(meta.GetClientIp())
}

// auditMetaRequestID 提取请求 ID。
func auditMetaRequestID(meta *adminv1.AuditMeta) string {
	if meta == nil {
		return ""
	}
	return strings.TrimSpace(meta.GetRequestId())
}
