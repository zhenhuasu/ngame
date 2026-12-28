package service

import (
	"context"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	"ngame/internal/admin/model"
)

// GetShopOrder 查询单个商店订单详情；用于管理端客服/财务排查，不写审计。
func (s *Service) GetShopOrder(ctx context.Context, req *adminv1.AdminGetShopOrderRequest) (*adminv1.ShopOrderInfo, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permOrderRead); err != nil {
		return nil, err
	}
	playerID := req.GetPlayerId()
	orderID := strings.TrimSpace(req.GetOrderId())
	if playerID <= 0 || orderID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and order_id required")
	}
	if s.shop == nil {
		return nil, status.Error(codes.Unavailable, "shop service unavailable")
	}
	reply, err := s.shop.GetOrder(ctx, &shopv1.GetOrderRequest{PlayerId: playerID, OrderId: orderID})
	if err != nil {
		return nil, wrapDownstream("get shop order", err)
	}
	return shopOrderToAdmin(reply), nil
}

// CloseShopOrder 关闭未扣款的 created 商店订单并归还限购额度。
//
// 关单属于低风险操作不走审批，但必须校验 order:close 权限并记录真实操作人审计。
func (s *Service) CloseShopOrder(ctx context.Context, req *adminv1.AdminCloseShopOrderRequest) (*adminv1.AdminShopOrderActionReply, error) {
	meta := req.GetAudit()
	playerID := req.GetPlayerId()
	orderID := strings.TrimSpace(req.GetOrderId())
	reason := strings.TrimSpace(req.GetReason())
	params := map[string]any{"player_id": playerID, "order_id": orderID, "reason": reason}
	fail := func(err error) (*adminv1.AdminShopOrderActionReply, error) {
		s.recordAction(ctx, meta, "close_shop_order", "shop_order", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permOrderClose); err != nil {
		return fail(err)
	}
	if playerID <= 0 || orderID == "" || reason == "" {
		return fail(status.Error(codes.InvalidArgument, "player_id, order_id and reason required"))
	}
	if s.shop == nil {
		return fail(status.Error(codes.Unavailable, "shop service unavailable"))
	}
	reply, err := s.shop.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
		PlayerId: playerID, OrderId: orderID, Reason: reason,
		Operator: auditMetaOperator(meta), RequestId: auditMetaRequestID(meta),
	})
	if err != nil {
		return fail(wrapDownstream("close shop order", err))
	}
	result := &adminv1.AdminShopOrderActionReply{
		Ok:        reply.GetOk(),
		Duplicate: reply.GetDuplicate(),
		Reason:    reply.GetReason(),
		Order:     shopOrderToAdmin(reply.GetOrder()),
	}
	if result.Reason == "" {
		result.Reason = result.Order.GetReason()
	}
	params["duplicate"] = reply.GetDuplicate()
	s.recordAction(ctx, meta, "close_shop_order", "shop_order", 0, params, nil)
	return result, nil
}

// RefundShopOrder 为商店已扣款/已发货订单发起整单退款，默认强制双人审批。
//
// approval_id 为空且策略要求审批时仅创建冻结参数的审批单并返回 approval_required；
// 审批通过后携同一 biz_id 与 approval_id 重试，实际执行只使用审批单冻结的玩家/订单/原因，
// 防止审批后被替换目标或金额。
func (s *Service) RefundShopOrder(ctx context.Context, req *adminv1.AdminRefundShopOrderRequest) (*adminv1.AdminShopRefundResult, error) {
	meta := req.GetAudit()
	playerID := req.GetPlayerId()
	orderID := strings.TrimSpace(req.GetOrderId())
	bizID := strings.TrimSpace(req.GetBizId())
	reason := strings.TrimSpace(req.GetReason())
	approvalID := strings.TrimSpace(req.GetApprovalId())
	params := map[string]any{
		"player_id": playerID, "order_id": orderID, "biz_id": bizID, "reason": reason,
	}
	fail := func(err error) (*adminv1.AdminShopRefundResult, error) {
		s.recordActionWithApproval(ctx, meta, approvalID, "refund_shop_order", "shop_order", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permOrderRefund); err != nil {
		return fail(err)
	}
	if playerID <= 0 || orderID == "" || bizID == "" || reason == "" {
		return fail(status.Error(codes.InvalidArgument, "player_id, order_id, biz_id and reason required"))
	}
	if s.shop == nil {
		return fail(status.Error(codes.Unavailable, "shop service unavailable"))
	}
	effective := shopRefundPayload{PlayerID: playerID, OrderID: orderID, BizID: bizID, Reason: reason}
	if approvalID == "" && s.policy.refundAlways {
		row, _, err := s.createApproval(ctx, meta, actionShopRefund, "shop_order", 0, bizID, effective)
		if err != nil {
			return fail(err)
		}
		// 审批单号在流程中是业务幂等键，返回给前端后可与同一 biz_id 一起重试。
		return &adminv1.AdminShopRefundResult{
			ApprovalRequired: true,
			ApprovalId:       row.ApprovalID,
			OrderId:          orderID,
			BizId:            bizID,
			Reason:           reason,
		}, nil
	}
	var approval *model.Approval
	if approvalID != "" {
		row, err := s.loadApprovedApproval(ctx, actionShopRefund, bizID, approvalID)
		if err != nil {
			return fail(err)
		}
		approval = row
		var payload shopRefundPayload
		if err := decodeApprovalPayload(row, &payload); err != nil {
			return fail(err)
		}
		if payload.PlayerID != playerID || payload.OrderID != orderID || payload.BizID != bizID {
			return fail(status.Error(codes.FailedPrecondition, "approval payload mismatch"))
		}
		effective = payload
		var saved adminv1.AdminShopRefundResult
		if approvalExecutedResult(row, &saved) {
			s.recordActionWithApproval(ctx, meta, approvalID, "refund_shop_order", "shop_order", 0, params, nil)
			return &saved, nil
		}
	}
	reply, err := s.shop.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId:   effective.PlayerID,
		OrderId:    effective.OrderID,
		BizId:      effective.BizID,
		Reason:     effective.Reason,
		Operator:   auditMetaOperator(meta),
		RequestId:  auditMetaRequestID(meta),
		ApprovalId: approvalID,
	})
	if err != nil {
		err = wrapDownstream("refund shop order", err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return fail(err)
	}
	result := &adminv1.AdminShopRefundResult{
		Ok:                 reply.GetOk(),
		Duplicate:          reply.GetDuplicate(),
		RefundId:           reply.GetRefundId(),
		OrderId:            reply.GetOrderId(),
		BizId:              reply.GetBizId(),
		Status:             reply.GetStatus(),
		Amount:             reply.GetAmount(),
		Currency:           reply.GetCurrency(),
		Reason:             reply.GetReason(),
		RewardRecoveryJson: reply.GetRewardRecoveryJson(),
		CostJson:           reply.GetCostJson(),
		Order:              shopOrderToAdmin(reply.GetOrder()),
	}
	if approval != nil {
		result.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, result)
	}
	s.recordActionWithApproval(ctx, meta, approvalID, "refund_shop_order", "shop_order", 0, params, nil)
	return result, nil
}

// GetPaymentOrder 按订单号查询充值订单详情。
func (s *Service) GetPaymentOrder(ctx context.Context, req *adminv1.AdminGetPaymentOrderRequest) (*adminv1.PaymentOrderInfo, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permOrderRead); err != nil {
		return nil, err
	}
	orderID := strings.TrimSpace(req.GetOrderId())
	if orderID == "" {
		return nil, status.Error(codes.InvalidArgument, "order_id required")
	}
	if s.payment == nil {
		return nil, status.Error(codes.Unavailable, "payment service unavailable")
	}
	reply, err := s.payment.AdminGetOrder(ctx, &paymentv1.AdminGetPaymentOrderRequest{OrderId: orderID})
	if err != nil {
		return nil, wrapDownstream("get payment order", err)
	}
	return paymentOrderToAdmin(reply), nil
}

// ClosePaymentOrder 关闭未支付充值订单；渠道未实现关单能力时由 payment 服务 fail-closed。
func (s *Service) ClosePaymentOrder(ctx context.Context, req *adminv1.AdminClosePaymentOrderRequest) (*adminv1.AdminPaymentOrderActionReply, error) {
	meta := req.GetAudit()
	orderID := strings.TrimSpace(req.GetOrderId())
	reason := strings.TrimSpace(req.GetReason())
	params := map[string]any{"order_id": orderID, "reason": reason}
	fail := func(err error) (*adminv1.AdminPaymentOrderActionReply, error) {
		s.recordAction(ctx, meta, "close_payment_order", "payment_order", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permOrderClose); err != nil {
		return fail(err)
	}
	if orderID == "" || reason == "" {
		return fail(status.Error(codes.InvalidArgument, "order_id and reason required"))
	}
	if s.payment == nil {
		return fail(status.Error(codes.Unavailable, "payment service unavailable"))
	}
	reply, err := s.payment.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{
		OrderId: orderID, Reason: reason,
		Operator: auditMetaOperator(meta), RequestId: auditMetaRequestID(meta),
	})
	if err != nil {
		return fail(wrapDownstream("close payment order", err))
	}
	result := &adminv1.AdminPaymentOrderActionReply{
		Ok:        reply.GetOk(),
		Duplicate: reply.GetDuplicate(),
		Reason:    reason,
		Order:     paymentOrderToAdmin(reply.GetOrder()),
	}
	params["duplicate"] = reply.GetDuplicate()
	s.recordAction(ctx, meta, "close_payment_order", "payment_order", 0, params, nil)
	return result, nil
}

// RefundPaymentOrder 为已支付充值订单发起整单退款，默认强制双人审批。
//
// 审批冻结订单号、biz_id 与原因；执行阶段由 payment 服务按“先扣回钱包金币、再请求渠道退款”
// 的顺序完成，任何一步失败都可在同一 biz_id/approval_id 下安全重试。
func (s *Service) RefundPaymentOrder(ctx context.Context, req *adminv1.AdminRefundPaymentOrderRequest) (*adminv1.AdminPaymentRefundResult, error) {
	meta := req.GetAudit()
	orderID := strings.TrimSpace(req.GetOrderId())
	bizID := strings.TrimSpace(req.GetBizId())
	reason := strings.TrimSpace(req.GetReason())
	approvalID := strings.TrimSpace(req.GetApprovalId())
	params := map[string]any{"order_id": orderID, "biz_id": bizID, "reason": reason}
	fail := func(err error) (*adminv1.AdminPaymentRefundResult, error) {
		s.recordActionWithApproval(ctx, meta, approvalID, "refund_payment_order", "payment_order", 0, params, err)
		return nil, err
	}
	if err := s.authorizeMeta(ctx, meta, permOrderRefund); err != nil {
		return fail(err)
	}
	if orderID == "" || bizID == "" || reason == "" {
		return fail(status.Error(codes.InvalidArgument, "order_id, biz_id and reason required"))
	}
	if s.payment == nil {
		return fail(status.Error(codes.Unavailable, "payment service unavailable"))
	}
	effective := paymentRefundPayload{OrderID: orderID, BizID: bizID, Reason: reason}
	if approvalID == "" && s.policy.refundAlways {
		row, _, err := s.createApproval(ctx, meta, actionPaymentRefund, "payment_order", 0, bizID, effective)
		if err != nil {
			return fail(err)
		}
		return &adminv1.AdminPaymentRefundResult{
			ApprovalRequired: true,
			ApprovalId:       row.ApprovalID,
			OrderId:          orderID,
			BizId:            bizID,
			Reason:           reason,
		}, nil
	}
	var approval *model.Approval
	if approvalID != "" {
		row, err := s.loadApprovedApproval(ctx, actionPaymentRefund, bizID, approvalID)
		if err != nil {
			return fail(err)
		}
		approval = row
		var payload paymentRefundPayload
		if err := decodeApprovalPayload(row, &payload); err != nil {
			return fail(err)
		}
		if payload.OrderID != orderID || payload.BizID != bizID {
			return fail(status.Error(codes.FailedPrecondition, "approval payload mismatch"))
		}
		effective = payload
		var saved adminv1.AdminPaymentRefundResult
		if approvalExecutedResult(row, &saved) {
			s.recordActionWithApproval(ctx, meta, approvalID, "refund_payment_order", "payment_order", 0, params, nil)
			return &saved, nil
		}
	}
	reply, err := s.payment.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId:    effective.OrderID,
		BizId:      effective.BizID,
		Reason:     effective.Reason,
		Operator:   auditMetaOperator(meta),
		RequestId:  auditMetaRequestID(meta),
		ApprovalId: approvalID,
	})
	if err != nil {
		err = wrapDownstream("refund payment order", err)
		if approval != nil {
			s.recordApprovalExecuteError(ctx, approval, err)
		}
		return fail(err)
	}
	result := &adminv1.AdminPaymentRefundResult{
		Ok:               reply.GetOk(),
		Duplicate:        reply.GetDuplicate(),
		RefundId:         reply.GetRefundId(),
		OrderId:          reply.GetOrderId(),
		BizId:            reply.GetBizId(),
		Status:           reply.GetStatus(),
		Amount:           reply.GetAmount(),
		Reason:           reply.GetReason(),
		WalletRefunded:   reply.GetWalletRefunded(),
		ChannelRefunded:  reply.GetChannelRefunded(),
		ChannelRefundId:  reply.GetChannelRefundId(),
		ItemRecoveryJson: reply.GetItemRecoveryJson(),
		ErrorMessage:     reply.GetErrorMessage(),
		Order:            paymentOrderToAdmin(reply.GetOrder()),
	}
	if approval != nil {
		result.ApprovalId = approval.ApprovalID
		s.markApprovalExecuted(ctx, approval, result)
	}
	s.recordActionWithApproval(ctx, meta, approvalID, "refund_payment_order", "payment_order", 0, params, nil)
	return result, nil
}

// shopOrderToAdmin 将 shop 订单回复投影为管理端订单结构；nil 安全返回 nil。
func shopOrderToAdmin(o *shopv1.OrderReply) *adminv1.ShopOrderInfo {
	if o == nil {
		return nil
	}
	return &adminv1.ShopOrderInfo{
		OrderId:    o.GetOrderId(),
		BizId:      o.GetBizId(),
		ProductId:  o.GetProductId(),
		Currency:   o.GetCurrency(),
		Price:      o.GetPrice(),
		RewardJson: o.GetRewardJson(),
		Status:     o.GetStatus(),
		Reason:     o.GetReason(),
		RetryCount: o.GetRetryCount(),
		CreatedAt:  o.GetCreatedAt(),
		UpdatedAt:  o.GetUpdatedAt(),
	}
}

// paymentOrderToAdmin 将 payment 订单回复投影为管理端订单结构；nil 安全返回 nil。
func paymentOrderToAdmin(o *paymentv1.OrderReply) *adminv1.PaymentOrderInfo {
	if o == nil {
		return nil
	}
	return &adminv1.PaymentOrderInfo{
		OrderId:   o.GetOrderId(),
		ProductId: o.GetProductId(),
		Amount:    o.GetAmount(),
		Gold:      o.GetGold(),
		ItemId:    o.GetItemId(),
		ItemCount: o.GetItemCount(),
		Status:    o.GetStatus(),
		Channel:   o.GetChannel(),
		PaidAt:    o.GetPaidAt(),
		CreatedAt: o.GetCreatedAt(),
	}
}
