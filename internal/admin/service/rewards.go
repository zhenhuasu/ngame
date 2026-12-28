package service

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/admin/model"
)

const (
	// adminGrantBizType 是 GM 发奖写入 wallet 账本的业务类型。
	adminGrantBizType = "admin_grant"
	// maxMailContentRunes 限制单封管理端邮件正文长度，避免超大文本落库。
	maxMailContentRunes = 4096
)

// GrantReward 管理端向玩家发放金币/钻石/经验/道具，强制 biz_id 作为统一幂等键。
//
// 金币/钻石走 wallet（biz_type=admin_grant），经验走 player.AddReward，道具走 inventory.AddItem
// （biz_id 追加 :item:<item_id> 后缀避免多道具互相冲突）；任一步失败可由同一 biz_id 重试补齐，
// 已成功步骤由下游幂等去重。每次调用（含失败）都写审计。
func (s *Service) GrantReward(ctx context.Context, req *adminv1.GrantRewardRequest) (*adminv1.GrantRewardReply, error) {
	meta := req.GetAudit()
	playerID := req.GetPlayerId()
	params := grantRewardParams(req)
	if err := s.authorizeMeta(ctx, meta, permPlayerReward); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
		return nil, err
	}
	if err := validateGrantRewardRequest(req); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
		return nil, err
	}
	if err := s.requireAccount(ctx, playerID); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
		return nil, err
	}
	effective := req
	maxItemCount := int64(0)
	for _, it := range req.GetItems() {
		if it.GetCount() > maxItemCount {
			maxItemCount = it.GetCount()
		}
	}
	needApproval := s.policy.needGrantApproval(req.GetGold(), req.GetDiamond(), req.GetExp(), maxItemCount)
	if needApproval && strings.TrimSpace(req.GetApprovalId()) == "" {
		payload := grantRewardPayload{
			PlayerID: playerID, Gold: req.GetGold(), Diamond: req.GetDiamond(), Exp: req.GetExp(),
			BizID: req.GetBizId(),
		}
		for _, it := range req.GetItems() {
			payload.Items = append(payload.Items, rewardItemPayload{ItemID: it.GetItemId(), Count: it.GetCount()})
		}
		row, _, err := s.createApproval(ctx, meta, actionGrantReward, "player", playerID, req.GetBizId(), payload)
		if err != nil {
			s.recordActionWithApproval(ctx, meta, "", "grant_reward", "player", playerID, params, err)
			return nil, err
		}
		return &adminv1.GrantRewardReply{
			Ok:               false,
			BizId:            req.GetBizId(),
			ApprovalRequired: true,
			ApprovalId:       row.ApprovalID,
		}, nil
	}
	var approval *model.Approval
	if strings.TrimSpace(req.GetApprovalId()) != "" {
		var err error
		approval, err = s.loadApprovedApproval(ctx, actionGrantReward, req.GetBizId(), req.GetApprovalId())
		if err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
			return nil, err
		}
		// 已执行审批单直接返回结果快照，避免重复请求再次触达下游。
		var saved adminv1.GrantRewardReply
		if approvalExecutedResult(approval, &saved) {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, nil)
			return &saved, nil
		}
		var payload grantRewardPayload
		if err := decodeApprovalPayload(approval, &payload); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
			return nil, err
		}
		effective = &adminv1.GrantRewardRequest{
			PlayerId: payload.PlayerID, Gold: payload.Gold, Diamond: payload.Diamond, Exp: payload.Exp,
			BizId: payload.BizID, Audit: meta, ApprovalId: req.GetApprovalId(),
		}
		for _, it := range payload.Items {
			effective.Items = append(effective.Items, &adminv1.RewardItem{ItemId: it.ItemID, Count: it.Count})
		}
		playerID = effective.GetPlayerId()
		params = grantRewardParams(effective)
		if err := validateGrantRewardRequest(effective); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
			return nil, err
		}
		if err := s.requireAccount(ctx, playerID); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
			return nil, err
		}
	}
	if err := s.applyReward(ctx, effective, playerID); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return nil, err
	}
	items := make([]*adminv1.RewardItem, 0, len(effective.GetItems()))
	for _, it := range effective.GetItems() {
		items = append(items, &adminv1.RewardItem{ItemId: it.GetItemId(), Count: it.GetCount()})
	}
	reply := &adminv1.GrantRewardReply{
		Ok:      true,
		BizId:   effective.GetBizId(),
		Gold:    effective.GetGold(),
		Diamond: effective.GetDiamond(),
		Exp:     effective.GetExp(),
		Items:   items,
	}
	if approval != nil {
		reply.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, reply)
	}
	s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "grant_reward", "player", playerID, params, nil)
	return reply, nil
}

// SendMail 管理端向玩家发送个人邮件，强制 biz_id 保证重试不重复发件。
func (s *Service) SendMail(ctx context.Context, req *adminv1.SendPlayerMailRequest) (*adminv1.SendPlayerMailReply, error) {
	meta := req.GetAudit()
	playerID := req.GetPlayerId()
	params := sendMailParams(req)
	if err := s.authorizeMeta(ctx, meta, permPlayerMail); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
		return nil, err
	}
	if err := validateSendMailRequest(req); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
		return nil, err
	}
	if err := s.requireAccount(ctx, playerID); err != nil {
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
		return nil, err
	}
	effective := req
	needApproval := s.policy.needMailApproval(req.GetGold(), req.GetDiamond(), req.GetItemCount())
	if needApproval && strings.TrimSpace(req.GetApprovalId()) == "" {
		payload := sendMailPayload{
			PlayerID: playerID, Title: req.GetTitle(), Content: req.GetContent(),
			Gold: req.GetGold(), Diamond: req.GetDiamond(), ItemID: req.GetItemId(),
			ItemCount: req.GetItemCount(), ExpireAt: req.GetExpireAt(), BizID: req.GetBizId(),
		}
		row, _, err := s.createApproval(ctx, meta, actionSendMail, "player", playerID, req.GetBizId(), payload)
		if err != nil {
			s.recordActionWithApproval(ctx, meta, "", "send_mail", "player", playerID, params, err)
			return nil, err
		}
		return &adminv1.SendPlayerMailReply{
			BizId: req.GetBizId(), ApprovalRequired: true, ApprovalId: row.ApprovalID,
		}, nil
	}
	var approval *model.Approval
	if strings.TrimSpace(req.GetApprovalId()) != "" {
		var err error
		approval, err = s.loadApprovedApproval(ctx, actionSendMail, req.GetBizId(), req.GetApprovalId())
		if err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
			return nil, err
		}
		var saved adminv1.SendPlayerMailReply
		if approvalExecutedResult(approval, &saved) {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, nil)
			return &saved, nil
		}
		var payload sendMailPayload
		if err := decodeApprovalPayload(approval, &payload); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
			return nil, err
		}
		effective = &adminv1.SendPlayerMailRequest{
			PlayerId: payload.PlayerID, Title: payload.Title, Content: payload.Content,
			Gold: payload.Gold, Diamond: payload.Diamond, ItemId: payload.ItemID,
			ItemCount: payload.ItemCount, ExpireAt: payload.ExpireAt, BizId: payload.BizID,
			Audit: meta, ApprovalId: req.GetApprovalId(),
		}
		playerID = effective.GetPlayerId()
		params = sendMailParams(effective)
		if err := validateSendMailRequest(effective); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
			return nil, err
		}
		if err := s.requireAccount(ctx, playerID); err != nil {
			s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
			return nil, err
		}
	}
	if s.mail == nil {
		err := status.Error(codes.Unavailable, "mail service unavailable")
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
		return nil, err
	}
	reply, err := s.mail.SendMail(ctx, &mailv1.SendMailRequest{
		PlayerId:  playerID,
		Title:     strings.TrimSpace(effective.GetTitle()),
		Content:   effective.GetContent(),
		Gold:      effective.GetGold(),
		Diamond:   effective.GetDiamond(),
		ItemId:    effective.GetItemId(),
		ItemCount: effective.GetItemCount(),
		ExpireAt:  effective.GetExpireAt(),
		BizId:     effective.GetBizId(),
	})
	if err != nil {
		err = wrapDownstream("send mail", err)
		s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return nil, err
	}
	result := &adminv1.SendPlayerMailReply{MailId: reply.GetMailId(), BizId: effective.GetBizId()}
	if approval != nil {
		result.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, result)
	}
	s.recordActionWithApproval(ctx, meta, req.GetApprovalId(), "send_mail", "player", playerID, params, nil)
	return result, nil
}

// applyReward 按下游领域幂等接口执行发奖；固定顺序保证重试时已成功步骤直接命中幂等。
func (s *Service) applyReward(ctx context.Context, req *adminv1.GrantRewardRequest, playerID int64) error {
	bizID := req.GetBizId()
	if gold := req.GetGold(); gold > 0 {
		if s.wallet == nil {
			return status.Error(codes.Unavailable, "wallet service unavailable")
		}
		if _, err := s.wallet.Credit(ctx, &walletv1.CreditRequest{
			PlayerId: playerID,
			Amount:   gold,
			BizType:  adminGrantBizType,
			BizId:    bizID,
			Currency: "gold",
		}); err != nil {
			return wrapDownstream("credit gold", err)
		}
	}
	if diamond := req.GetDiamond(); diamond > 0 {
		if s.wallet == nil {
			return status.Error(codes.Unavailable, "wallet service unavailable")
		}
		if _, err := s.wallet.Credit(ctx, &walletv1.CreditRequest{
			PlayerId: playerID,
			Amount:   diamond,
			BizType:  adminGrantBizType,
			BizId:    bizID,
			Currency: "diamond",
		}); err != nil {
			return wrapDownstream("credit diamond", err)
		}
	}
	if exp := req.GetExp(); exp > 0 {
		if s.player == nil {
			return status.Error(codes.Unavailable, "player service unavailable")
		}
		if _, err := s.player.AddReward(ctx, &playerv1.AddRewardRequest{
			PlayerId: playerID,
			Exp:      exp,
			BizId:    bizID,
		}); err != nil {
			return wrapDownstream("grant exp", err)
		}
	}
	for _, it := range req.GetItems() {
		if s.inventory == nil {
			return status.Error(codes.Unavailable, "inventory service unavailable")
		}
		if _, err := s.inventory.AddItem(ctx, &inventoryv1.AddItemRequest{
			PlayerId: playerID,
			ItemId:   it.GetItemId(),
			Count:    it.GetCount(),
			BizId:    fmt.Sprintf("%s:item:%d", bizID, it.GetItemId()),
		}); err != nil {
			return wrapDownstream(fmt.Sprintf("grant item %d", it.GetItemId()), err)
		}
	}
	return nil
}

// requireAccount 确认玩家账号存在，避免 GM 操作写到错误 ID 的新建账户/孤儿数据上。
func (s *Service) requireAccount(ctx context.Context, playerID int64) error {
	acc, err := s.repo.GetAccount(ctx, playerID)
	if err != nil {
		s.logger.Error("query account for admin action",
			zap.Int64("player_id", playerID), zap.Error(err))
		return status.Error(codes.Internal, "query account failed")
	}
	if acc == nil {
		return status.Error(codes.NotFound, "account not found")
	}
	return nil
}

// validateGrantRewardRequest 校验发奖参数、数值上限与道具列表。
func validateGrantRewardRequest(req *adminv1.GrantRewardRequest) error {
	if req.GetPlayerId() <= 0 {
		return status.Error(codes.InvalidArgument, "player_id required")
	}
	if err := validateBizID(req.GetBizId()); err != nil {
		return err
	}
	gold, diamond, exp := req.GetGold(), req.GetDiamond(), req.GetExp()
	if gold < 0 || diamond < 0 || exp < 0 {
		return status.Error(codes.InvalidArgument, "reward values must be non-negative")
	}
	if gold > maxGrantAmount || diamond > maxGrantAmount || exp > maxGrantAmount {
		return status.Error(codes.InvalidArgument, "reward value exceeds limit")
	}
	items := req.GetItems()
	if len(items) > maxRewardItems {
		return status.Error(codes.InvalidArgument, "too many reward items")
	}
	if gold == 0 && diamond == 0 && exp == 0 && len(items) == 0 {
		return status.Error(codes.InvalidArgument, "empty reward")
	}
	// 同一 biz_id 下每个道具使用 :item:<item_id> 作为幂等键，重复 item_id 会互相命中幂等，
	// 导致客户端预期数量与实际到账不一致，因此直接拒绝重复项。
	seen := make(map[int32]struct{}, len(items))
	for _, it := range items {
		if it.GetItemId() <= 0 || it.GetCount() <= 0 {
			return status.Error(codes.InvalidArgument, "item_id and count must be positive")
		}
		if it.GetCount() > maxGrantAmount {
			return status.Error(codes.InvalidArgument, "item count exceeds limit")
		}
		if _, ok := seen[it.GetItemId()]; ok {
			return status.Error(codes.InvalidArgument, "duplicate item_id")
		}
		seen[it.GetItemId()] = struct{}{}
	}
	return nil
}

// validateSendMailRequest 校验发件参数、附件与过期时间。
func validateSendMailRequest(req *adminv1.SendPlayerMailRequest) error {
	if req.GetPlayerId() <= 0 {
		return status.Error(codes.InvalidArgument, "player_id required")
	}
	if err := validateBizID(req.GetBizId()); err != nil {
		return err
	}
	title := strings.TrimSpace(req.GetTitle())
	if title == "" {
		return status.Error(codes.InvalidArgument, "title required")
	}
	if utf8.RuneCountInString(title) > 128 {
		return status.Error(codes.InvalidArgument, "title too long")
	}
	if utf8.RuneCountInString(req.GetContent()) > maxMailContentRunes {
		return status.Error(codes.InvalidArgument, "content too long")
	}
	if req.GetGold() < 0 || req.GetDiamond() < 0 {
		return status.Error(codes.InvalidArgument, "reward values must be non-negative")
	}
	if req.GetGold() > maxGrantAmount || req.GetDiamond() > maxGrantAmount {
		return status.Error(codes.InvalidArgument, "reward value exceeds limit")
	}
	if req.GetItemId() < 0 || req.GetItemCount() < 0 {
		return status.Error(codes.InvalidArgument, "item_id and item_count must be non-negative")
	}
	hasItemID := req.GetItemId() > 0
	hasItemCount := req.GetItemCount() > 0
	if hasItemID != hasItemCount {
		return status.Error(codes.InvalidArgument, "item_id and item_count must both be positive or both zero")
	}
	if req.GetItemCount() > maxGrantAmount {
		return status.Error(codes.InvalidArgument, "item_count exceeds limit")
	}
	if req.GetExpireAt() < 0 {
		return status.Error(codes.InvalidArgument, "expire_at must be non-negative")
	}
	if req.GetExpireAt() > 0 && req.GetExpireAt() <= time.Now().Unix() {
		return status.Error(codes.InvalidArgument, "expire_at must be in the future")
	}
	return nil
}

// validateBizID 强制业务幂等键非空且不超过现有列宽。
func validateBizID(bizID string) error {
	if strings.TrimSpace(bizID) == "" {
		return status.Error(codes.InvalidArgument, "biz_id required")
	}
	if len(bizID) > 128 {
		return status.Error(codes.InvalidArgument, "biz_id too long")
	}
	return nil
}

// grantRewardParams 构造写审计用的请求参数快照（脱敏与截断由审计层统一负责）。
func grantRewardParams(req *adminv1.GrantRewardRequest) map[string]any {
	params := map[string]any{
		"biz_id":  req.GetBizId(),
		"gold":    req.GetGold(),
		"diamond": req.GetDiamond(),
		"exp":     req.GetExp(),
	}
	if items := req.GetItems(); len(items) > 0 {
		out := make([]map[string]any, 0, len(items))
		for _, it := range items {
			out = append(out, map[string]any{"item_id": it.GetItemId(), "count": it.GetCount()})
		}
		params["items"] = out
	}
	return params
}

// sendMailParams 构造发邮件审计参数快照。
func sendMailParams(req *adminv1.SendPlayerMailRequest) map[string]any {
	return map[string]any{
		"biz_id":     req.GetBizId(),
		"title":      req.GetTitle(),
		"content":    req.GetContent(),
		"gold":       req.GetGold(),
		"diamond":    req.GetDiamond(),
		"item_id":    req.GetItemId(),
		"item_count": req.GetItemCount(),
		"expire_at":  req.GetExpireAt(),
	}
}

// wrapDownstream 保留下游 gRPC 状态码并补充操作上下文，便于网关映射错误码与审计定位。
func wrapDownstream(prefix string, err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return status.Errorf(codes.Unavailable, "%s: %v", prefix, err)
	}
	return status.Errorf(st.Code(), "%s: %s", prefix, st.Message())
}
