// Package opsauth 封装管理端透传操作人的服务端二次鉴权与审计写入。
//
// 网关层已做一次管理端权限校验，但内部 gRPC 可被绕过网关直接调用，因此业务服务仍需：
//  1. 对携带会话管理员（operator_id>0）的写操作调用 admin.AuthorizeAdmin 二次校验权限；
//     静态 break-glass token（operator_id=0）沿用内部任务放行约定；
//  2. 写操作（无论成功失败）调用 admin.RecordAudit 补写审计，失败仅记录日志不改变业务结果。
package opsauth

import (
	"context"
	"encoding/json"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
)

// defaultTimeout 是鉴权与审计远程调用的固定超时，避免 admin 抖动拖垮业务请求。
const defaultTimeout = 2 * time.Second

// AuditEntry 描述一次管理端操作审计，字段与 admin.RecordAuditRequest 对齐。
type AuditEntry struct {
	Action     string
	TargetType string
	TargetID   int64
	Operator   string
	OperatorID int64
	RequestID  string
	Params     map[string]any
	// Err 为业务操作结果错误；nil 表示成功，非 nil 时审计 Result=failed 并记录错误摘要。
	Err error
}

// Authorizer 封装管理端二次鉴权与审计写入，可由各业务服务共享复用。
type Authorizer struct {
	client  adminv1.AdminClient
	logger  *zap.Logger
	service string
	timeout time.Duration
}

// New 构造管理端鉴权/审计器；service 用于日志区分来源服务（如 social/arena），logger 为 nil 时丢弃日志。
func New(client adminv1.AdminClient, logger *zap.Logger, service string) *Authorizer {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Authorizer{
		client:  client,
		logger:  logger,
		service: service,
		timeout: defaultTimeout,
	}
}

// Authorize 调用 admin 服务做服务端权限二次校验。
//
// operator_id<=0 代表静态 break-glass token 或内部任务，沿用 admin 服务约定放行；
// operator_id>0 时必须通过远程校验，admin 客户端缺失返回 Unavailable，无权限返回 PermissionDenied。
func (a *Authorizer) Authorize(ctx context.Context, operatorID int64, operator, permission string) error {
	if operatorID <= 0 {
		return nil
	}
	if a == nil || a.client == nil {
		return status.Error(codes.Unavailable, "admin service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	reply, err := a.client.AuthorizeAdmin(callCtx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operatorID,
		Operator:   operator,
		Permission: permission,
	})
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
			return status.Error(codes.PermissionDenied, "permission "+permission+" required")
		}
		return status.Error(codes.Unavailable, "authorize admin failed")
	}
	if !reply.GetOk() {
		return status.Error(codes.PermissionDenied, "permission "+permission+" required")
	}
	return nil
}

// Audit 将管理端操作写入 admin_audit_log；审计失败只记日志，不改变业务结果。
//
// 审计写入使用 context.WithoutCancel 脱离请求取消，避免客户端断开导致已成功操作漏审计；
// 参数 JSON 序列化失败时退化为 "{}"，保证审计记录本身仍可写入。
func (a *Authorizer) Audit(ctx context.Context, entry AuditEntry) {
	if a == nil || a.client == nil {
		return
	}
	result := "success"
	errMsg := ""
	if entry.Err != nil {
		result = "failed"
		errMsg = entry.Err.Error()
	}
	body := "{}"
	if len(entry.Params) > 0 {
		if raw, err := json.Marshal(entry.Params); err == nil {
			body = string(raw)
		}
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.timeout)
	defer cancel()
	if _, err := a.client.RecordAudit(auditCtx, &adminv1.RecordAuditRequest{
		Action:       entry.Action,
		TargetType:   entry.TargetType,
		TargetId:     entry.TargetID,
		Operator:     entry.Operator,
		OperatorId:   entry.OperatorID,
		ParamsJson:   body,
		Result:       result,
		ErrorMessage: errMsg,
		RequestId:    entry.RequestID,
	}); err != nil {
		a.logger.Warn("record "+a.service+" admin audit failed",
			zap.String("action", entry.Action), zap.Error(err))
	}
}
