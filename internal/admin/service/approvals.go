package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
)

// approvalTTL 是待审批单默认有效期，超时后需重新发起申请。
const approvalTTL = 24 * time.Hour

// 审批动作常量。与审计 action、审批 payload 一一对应。
const (
	actionGrantReward    = "grant_reward"
	actionSendMail       = "send_mail"
	actionShopRefund     = "shop_refund"
	actionPaymentRefund  = "payment_refund"
	actionConfigPublish  = "config_publish"
	actionConfigRollback = "config_rollback"
)

// rewardItemPayload 是发奖审批冻结 payload 中的道具条目。
type rewardItemPayload struct {
	ItemID int32 `json:"item_id"`
	Count  int64 `json:"count"`
}

// grantRewardPayload 是发奖审批冻结参数；执行阶段完全使用该快照，忽略调用方新传金额。
type grantRewardPayload struct {
	PlayerID int64               `json:"player_id"`
	Gold     int64               `json:"gold"`
	Diamond  int64               `json:"diamond"`
	Exp      int64               `json:"exp"`
	Items    []rewardItemPayload `json:"items,omitempty"`
	BizID    string              `json:"biz_id"`
}

// sendMailPayload 是发邮件审批冻结参数。
type sendMailPayload struct {
	PlayerID  int64  `json:"player_id"`
	Title     string `json:"title"`
	Content   string `json:"content"`
	Gold      int64  `json:"gold"`
	Diamond   int64  `json:"diamond"`
	ItemID    int32  `json:"item_id"`
	ItemCount int64  `json:"item_count"`
	ExpireAt  int64  `json:"expire_at"`
	BizID     string `json:"biz_id"`
}

// shopRefundPayload 是商店退款审批冻结参数。
type shopRefundPayload struct {
	PlayerID int64  `json:"player_id"`
	OrderID  string `json:"order_id"`
	BizID    string `json:"biz_id"`
	Reason   string `json:"reason"`
}

// paymentRefundPayload 是充值退款审批冻结参数。
type paymentRefundPayload struct {
	OrderID string `json:"order_id"`
	BizID   string `json:"biz_id"`
	Reason  string `json:"reason"`
}

// configPublishPayload 是配置发布审批冻结参数。
type configPublishPayload struct {
	ConfigType      string `json:"config_type"`
	ConfigKey       string `json:"config_key"`
	ConfigJSON      string `json:"config_json"`
	ExpectedVersion int32  `json:"expected_version"`
	Reason          string `json:"reason"`
}

// configRollbackPayload 是配置回滚审批冻结参数。
type configRollbackPayload struct {
	ConfigType      string `json:"config_type"`
	ConfigKey       string `json:"config_key"`
	TargetVersion   int32  `json:"target_version"`
	ExpectedVersion int32  `json:"expected_version"`
	Reason          string `json:"reason"`
}

// payloadHash 计算审批 payload 的 SHA-256，用于拒绝审批单落库后被篡改。
func payloadHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// approvalPayloadRaw 将 payload 序列化为冻结 JSON 并返回哈希。
func approvalPayloadRaw(payload any) (string, string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	return string(raw), payloadHash(string(raw)), nil
}

// createApproval 创建或幂等返回同一 (action, biz_id) 的待审批单。
//
// 同一 biz_id 但 payload 哈希不同说明调用方复用幂等键却修改了参数，直接拒绝，
// 避免出现“先申请小额审批、再改大额执行”的绕过。
func (s *Service) createApproval(ctx context.Context, meta *adminv1.AuditMeta, action, targetType string,
	targetID int64, bizID string, payload any) (*model.Approval, bool, error) {
	raw, hash, err := approvalPayloadRaw(payload)
	if err != nil {
		return nil, false, status.Error(codes.Internal, "encode approval payload failed")
	}
	existing, err := s.repo.GetApprovalByBiz(ctx, action, bizID)
	if err != nil {
		return nil, false, status.Error(codes.Internal, "query approval failed")
	}
	if existing != nil {
		if existing.PayloadHash != hash {
			return nil, false, status.Error(codes.FailedPrecondition,
				"biz_id already used by an approval with different payload")
		}
		return existing, false, nil
	}
	now := time.Now()
	approvalID, err := newApprovalID()
	if err != nil {
		return nil, false, status.Error(codes.Internal, "generate approval id failed")
	}
	row := &model.Approval{
		ApprovalID:    approvalID,
		Action:        action,
		TargetType:    targetType,
		TargetID:      targetID,
		BizID:         bizID,
		PayloadJSON:   raw,
		PayloadHash:   hash,
		RequestedBy:   auditMetaOperator(meta),
		RequestedByID: auditMetaOperatorID(meta),
		Status:        model.ApprovalPending,
		ExpiresAt:     now.Add(approvalTTL).Unix(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.repo.CreateApproval(ctx, row); err != nil {
		// 并发同 biz_id 申请时唯一键冲突，回读已存在记录按哈希判断是否幂等。
		if again, gerr := s.repo.GetApprovalByBiz(ctx, action, bizID); gerr == nil && again != nil {
			if again.PayloadHash != hash {
				return nil, false, status.Error(codes.FailedPrecondition,
					"biz_id already used by an approval with different payload")
			}
			return again, false, nil
		}
		s.logger.Error("create approval", zap.String("action", action), zap.String("biz_id", bizID), zap.Error(err))
		return nil, false, status.Error(codes.Internal, "create approval failed")
	}
	s.recordAction(ctx, meta, "create_approval", "approval", row.ID, map[string]any{
		"approval_id": row.ApprovalID,
		"action":      action,
		"biz_id":      bizID,
		"target_type": targetType,
		"target_id":   targetID,
		"expires_at":  row.ExpiresAt,
	}, nil)
	return row, true, nil
}

// refreshApprovalExpiry 将已过期的 pending 审批单条件更新为 expired，防止后续误批准。
func (s *Service) refreshApprovalExpiry(ctx context.Context, row *model.Approval) {
	if row == nil || row.Status != model.ApprovalPending || row.ExpiresAt <= 0 {
		return
	}
	now := time.Now()
	if now.Unix() <= row.ExpiresAt {
		return
	}
	changed, err := s.repo.TransitionApprovalStatus(ctx, row.ID, model.ApprovalPending,
		model.ApprovalExpired, "system", 0, "approval expired", now)
	if err == nil && changed {
		row.Status = model.ApprovalExpired
		row.UpdatedAt = now
	}
}

// loadApprovedApproval 校验审批单已批准、未篡改且与当前操作匹配。
//
// bizID 非空时要求审批单 biz_id 一致；配置发布等缺少调用方 biz_id 的场景允许传空，
// 由审批单自身保存的 biz_id 与冻结 payload 驱动执行。
func (s *Service) loadApprovedApproval(ctx context.Context, action, bizID, approvalID string) (*model.Approval, error) {
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return nil, status.Error(codes.InvalidArgument, "approval_id required")
	}
	row, err := s.repo.GetApprovalByApprovalID(ctx, approvalID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query approval failed")
	}
	if row == nil {
		return nil, status.Error(codes.NotFound, "approval not found")
	}
	if row.Action != action {
		return nil, status.Error(codes.FailedPrecondition, "approval action mismatch")
	}
	if bizID != "" && row.BizID != bizID {
		return nil, status.Error(codes.FailedPrecondition, "approval biz_id mismatch")
	}
	s.refreshApprovalExpiry(ctx, row)
	switch row.Status {
	case model.ApprovalApproved, model.ApprovalExecuted:
		if payloadHash(row.PayloadJSON) != row.PayloadHash {
			return nil, status.Error(codes.FailedPrecondition, "approval payload hash mismatch")
		}
		return row, nil
	case model.ApprovalPending:
		return nil, status.Error(codes.FailedPrecondition, "approval pending")
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "approval status is %s", row.Status)
	}
}

// decodeApprovalPayload 将冻结 payload 解析到目标结构。
func decodeApprovalPayload(row *model.Approval, dst any) error {
	if err := json.Unmarshal([]byte(row.PayloadJSON), dst); err != nil {
		return status.Error(codes.FailedPrecondition, "approval payload invalid")
	}
	return nil
}

// markApprovalExecuted 记录审批执行成功与结果快照；此后同审批单重试返回同一结果。
func (s *Service) markApprovalExecuted(ctx context.Context, row *model.Approval, result proto.Message) {
	var resultJSON string
	if result != nil {
		if raw, err := protojson.Marshal(result); err == nil {
			resultJSON = string(raw)
		}
	}
	if err := s.repo.MarkApprovalExecuted(ctx, row.ID, time.Now(), resultJSON); err != nil {
		s.logger.Error("mark approval executed failed",
			zap.String("approval_id", row.ApprovalID), zap.Error(err))
		return
	}
	row.Status = model.ApprovalExecuted
	row.ResultJSON = resultJSON
}

// approvalExecutedResult 尝试把已执行审批单的结果快照解码为当前响应，支持幂等重试。
func approvalExecutedResult(row *model.Approval, dst proto.Message) bool {
	if row == nil || row.Status != model.ApprovalExecuted || row.ResultJSON == "" {
		return false
	}
	if err := protojson.Unmarshal([]byte(row.ResultJSON), dst); err != nil {
		return false
	}
	return true
}

// recordApprovalExecuteError 记录审批执行失败原因，保持 approved 状态允许重试。
func (s *Service) recordApprovalExecuteError(ctx context.Context, row *model.Approval, err error) {
	if row == nil || err == nil {
		return
	}
	if serr := s.repo.SetApprovalError(ctx, row.ID, err.Error(), time.Now()); serr != nil {
		s.logger.Warn("record approval error failed",
			zap.String("approval_id", row.ApprovalID), zap.Error(serr))
	}
}

// approvalInfo 将审批模型转换为 proto。
func approvalInfo(row *model.Approval) *adminv1.ApprovalInfo {
	if row == nil {
		return nil
	}
	return &adminv1.ApprovalInfo{
		Id:              row.ID,
		ApprovalId:      row.ApprovalID,
		Action:          row.Action,
		TargetType:      row.TargetType,
		TargetId:        row.TargetID,
		BizId:           row.BizID,
		PayloadJson:     row.PayloadJSON,
		RequestedBy:     row.RequestedBy,
		RequestedById:   row.RequestedByID,
		Status:          row.Status,
		Approver:        row.Approver,
		ApproverId:      row.ApproverID,
		ApprovalComment: row.ApprovalComment,
		ExpiresAt:       row.ExpiresAt,
		ExecutedAt:      row.ExecutedAt,
		ErrorMessage:    row.ErrorMessage,
		CreatedAt:       unixOrZero(row.CreatedAt),
		UpdatedAt:       unixOrZero(row.UpdatedAt),
	}
}

// ListApprovals 按状态/动作/申请人筛选审批单，主键倒序游标分页。
func (s *Service) ListApprovals(ctx context.Context, req *adminv1.ListApprovalsRequest) (*adminv1.ListApprovalsReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permApprovalRead); err != nil {
		return nil, err
	}
	if req.GetBeforeId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "before_id must be non-negative")
	}
	limit := normalizeLimit(req.GetLimit())
	rows, err := s.repo.ListApprovals(ctx, repo.ApprovalFilter{
		Status:      strings.TrimSpace(req.GetStatus()),
		Action:      strings.TrimSpace(req.GetAction()),
		RequestedBy: strings.TrimSpace(req.GetRequestedBy()),
		BeforeID:    req.GetBeforeId(),
		Limit:       limit + 1,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "list approvals failed")
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	reply := &adminv1.ListApprovalsReply{
		Approvals: make([]*adminv1.ApprovalInfo, 0, len(rows)),
		HasMore:   hasMore,
	}
	for i := range rows {
		reply.Approvals = append(reply.Approvals, approvalInfo(&rows[i]))
	}
	if len(rows) > 0 {
		reply.NextBeforeId = rows[len(rows)-1].ID
	}
	return reply, nil
}

// GetApproval 按审批单号查询详情。
func (s *Service) GetApproval(ctx context.Context, req *adminv1.GetApprovalRequest) (*adminv1.ApprovalInfo, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permApprovalRead); err != nil {
		return nil, err
	}
	approvalID := strings.TrimSpace(req.GetApprovalId())
	if approvalID == "" {
		return nil, status.Error(codes.InvalidArgument, "approval_id required")
	}
	row, err := s.repo.GetApprovalByApprovalID(ctx, approvalID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query approval failed")
	}
	if row == nil {
		return nil, status.Error(codes.NotFound, "approval not found")
	}
	s.refreshApprovalExpiry(ctx, row)
	return approvalInfo(row), nil
}

// loadApprovalForDecision 读取待审批单并校验过期与双人分离（申请人不能审批/驳回自己的申请）。
func (s *Service) loadApprovalForDecision(ctx context.Context, meta *adminv1.AuditMeta, approvalID string) (*model.Approval, error) {
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return nil, status.Error(codes.InvalidArgument, "approval_id required")
	}
	row, err := s.repo.GetApprovalByApprovalID(ctx, approvalID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query approval failed")
	}
	if row == nil {
		return nil, status.Error(codes.NotFound, "approval not found")
	}
	s.refreshApprovalExpiry(ctx, row)
	if row.Status != model.ApprovalPending {
		return nil, status.Errorf(codes.FailedPrecondition, "approval already %s", row.Status)
	}
	approverID := auditMetaOperatorID(meta)
	approverName := auditMetaOperator(meta)
	if (approverID > 0 && approverID == row.RequestedByID) || approverName == row.RequestedBy {
		return nil, status.Error(codes.PermissionDenied, "requester cannot approve own request")
	}
	return row, nil
}

// ApproveApproval 批准待审批单；批准后由原业务操作携 approval_id 执行冻结参数。
func (s *Service) ApproveApproval(ctx context.Context, req *adminv1.ApproveApprovalRequest) (*adminv1.ApprovalInfo, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permApprovalReview); err != nil {
		return nil, err
	}
	params := map[string]any{"approval_id": req.GetApprovalId(), "comment": req.GetComment()}
	fail := func(err error) (*adminv1.ApprovalInfo, error) {
		s.recordAction(ctx, meta, "approve_approval", "approval", 0, params, err)
		return nil, err
	}
	row, err := s.loadApprovalForDecision(ctx, meta, req.GetApprovalId())
	if err != nil {
		return fail(err)
	}
	comment := truncateApprovalComment(req.GetComment())
	now := time.Now()
	changed, err := s.repo.TransitionApprovalStatus(ctx, row.ID, model.ApprovalPending,
		model.ApprovalApproved, auditMetaOperator(meta), auditMetaOperatorID(meta), comment, now)
	if err != nil {
		return fail(status.Error(codes.Internal, "approve failed"))
	}
	if !changed {
		return fail(status.Error(codes.FailedPrecondition, "approval status changed concurrently"))
	}
	row.Status = model.ApprovalApproved
	row.Approver = auditMetaOperator(meta)
	row.ApproverID = auditMetaOperatorID(meta)
	row.ApprovalComment = comment
	row.UpdatedAt = now
	params["action"] = row.Action
	params["biz_id"] = row.BizID
	s.recordAction(ctx, meta, "approve_approval", "approval", row.ID, params, nil)
	return approvalInfo(row), nil
}

// RejectApproval 驳回待审批单，驳回后不可执行。
func (s *Service) RejectApproval(ctx context.Context, req *adminv1.RejectApprovalRequest) (*adminv1.ApprovalInfo, error) {
	meta := req.GetAudit()
	if err := s.authorizeMeta(ctx, meta, permApprovalReview); err != nil {
		return nil, err
	}
	params := map[string]any{"approval_id": req.GetApprovalId(), "comment": req.GetComment()}
	fail := func(err error) (*adminv1.ApprovalInfo, error) {
		s.recordAction(ctx, meta, "reject_approval", "approval", 0, params, err)
		return nil, err
	}
	row, err := s.loadApprovalForDecision(ctx, meta, req.GetApprovalId())
	if err != nil {
		return fail(err)
	}
	comment := truncateApprovalComment(req.GetComment())
	now := time.Now()
	changed, err := s.repo.TransitionApprovalStatus(ctx, row.ID, model.ApprovalPending,
		model.ApprovalRejected, auditMetaOperator(meta), auditMetaOperatorID(meta), comment, now)
	if err != nil {
		return fail(status.Error(codes.Internal, "reject failed"))
	}
	if !changed {
		return fail(status.Error(codes.FailedPrecondition, "approval status changed concurrently"))
	}
	row.Status = model.ApprovalRejected
	row.Approver = auditMetaOperator(meta)
	row.ApproverID = auditMetaOperatorID(meta)
	row.ApprovalComment = comment
	row.UpdatedAt = now
	params["action"] = row.Action
	params["biz_id"] = row.BizID
	s.recordAction(ctx, meta, "reject_approval", "approval", row.ID, params, nil)
	return approvalInfo(row), nil
}

// CancelApproval 由申请人或审批员取消待审批单。
func (s *Service) CancelApproval(ctx context.Context, req *adminv1.CancelApprovalRequest) (*adminv1.ApprovalInfo, error) {
	meta := req.GetAudit()
	params := map[string]any{"approval_id": req.GetApprovalId(), "comment": req.GetComment()}
	fail := func(err error) (*adminv1.ApprovalInfo, error) {
		s.recordAction(ctx, meta, "cancel_approval", "approval", 0, params, err)
		return nil, err
	}
	approvalID := strings.TrimSpace(req.GetApprovalId())
	if approvalID == "" {
		return fail(status.Error(codes.InvalidArgument, "approval_id required"))
	}
	row, err := s.repo.GetApprovalByApprovalID(ctx, approvalID)
	if err != nil {
		return fail(status.Error(codes.Internal, "query approval failed"))
	}
	if row == nil {
		return fail(status.Error(codes.NotFound, "approval not found"))
	}
	if err := s.authorizeCancelApproval(ctx, meta, row); err != nil {
		return fail(err)
	}
	s.refreshApprovalExpiry(ctx, row)
	if row.Status != model.ApprovalPending {
		return fail(status.Errorf(codes.FailedPrecondition, "approval already %s", row.Status))
	}
	comment := truncateApprovalComment(req.GetComment())
	now := time.Now()
	changed, err := s.repo.TransitionApprovalStatus(ctx, row.ID, model.ApprovalPending,
		model.ApprovalCancelled, auditMetaOperator(meta), auditMetaOperatorID(meta), comment, now)
	if err != nil {
		return fail(status.Error(codes.Internal, "cancel failed"))
	}
	if !changed {
		return fail(status.Error(codes.FailedPrecondition, "approval status changed concurrently"))
	}
	row.Status = model.ApprovalCancelled
	row.Approver = auditMetaOperator(meta)
	row.ApproverID = auditMetaOperatorID(meta)
	row.ApprovalComment = comment
	row.UpdatedAt = now
	params["action"] = row.Action
	params["biz_id"] = row.BizID
	s.recordAction(ctx, meta, "cancel_approval", "approval", row.ID, params, nil)
	return approvalInfo(row), nil
}

// authorizeCancelApproval 允许申请人本人或拥有审批权限的管理员取消待审批单。
func (s *Service) authorizeCancelApproval(ctx context.Context, meta *adminv1.AuditMeta, row *model.Approval) error {
	if meta == nil || meta.GetOperatorId() <= 0 {
		return nil
	}
	if meta.GetOperatorId() == row.RequestedByID || auditMetaOperator(meta) == row.RequestedBy {
		return nil
	}
	roles, err := s.repo.GetAdminUserRoles(ctx, meta.GetOperatorId())
	if err != nil {
		return status.Error(codes.Internal, "authorize failed")
	}
	perms, err := s.repo.GetAdminRolePermissions(ctx, roles)
	if err != nil {
		return status.Error(codes.Internal, "authorize failed")
	}
	if !hasPermission(perms, permApprovalReview) {
		return status.Error(codes.PermissionDenied, "only requester or reviewer can cancel approval")
	}
	return nil
}

// truncateApprovalComment 限制审批备注长度，避免超过数据库列宽。
func truncateApprovalComment(comment string) string {
	c := strings.TrimSpace(comment)
	if len(c) > 255 {
		c = c[:255]
	}
	return c
}
