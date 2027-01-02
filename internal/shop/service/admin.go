package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/shop/model"
	"ngame/internal/shop/repo"
	"ngame/pkg/grpcx"
	"ngame/pkg/grpcx/errs"
)

const (
	// adminReasonMaxLen 限制管理端关单/退款原因长度，与错误列宽保持一致。
	adminReasonMaxLen = 255
	// adminBizIDMaxLen 限制退款幂等键长度，兼容各表列宽。
	adminBizIDMaxLen = 64
)

// AdminCloseOrder 关闭尚未扣款的 created 订单并归还限购额度。
//
// 仅 created → closed 允许关闭；已 closed 重复请求返回 duplicate=true；
// 已进入 charging/charged/delivered/refunding 的订单拒绝关闭，必须走退款流程，
// 避免在途扣款或已发货订单被误关。关闭成功才归还限购，保证每个订单只归还一次。
func (s *Service) AdminCloseOrder(ctx context.Context, req *shopv1.AdminCloseShopOrderRequest) (*shopv1.AdminShopOrderActionReply, error) {
	playerID := req.GetPlayerId()
	orderID := strings.TrimSpace(req.GetOrderId())
	reason := strings.TrimSpace(req.GetReason())
	if playerID <= 0 || orderID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and order_id required")
	}
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason required")
	}
	if len(reason) > adminReasonMaxLen {
		reason = reason[:adminReasonMaxLen]
	}
	order, err := s.repo.GetOrder(ctx, playerID, orderID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query order failed", err)
	}
	if order == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	if order.Status == model.StatusClosed {
		return &shopv1.AdminShopOrderActionReply{
			Ok: true, Duplicate: true, Reason: order.Reason, Order: toOrderReply(order),
		}, nil
	}
	if order.Status != model.StatusCreated {
		return nil, status.Errorf(codes.FailedPrecondition, "order in status %s cannot be closed", order.Status)
	}
	changed, err := s.repo.MarkClosed(ctx, playerID, orderID, reason)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "close order failed", err)
	}
	if changed {
		s.releaseOrderLimit(ctx, order)
	}
	latest, err := s.repo.GetOrder(ctx, playerID, orderID)
	if err != nil || latest == nil {
		if err == nil {
			err = fmt.Errorf("order %s not found after reload", orderID)
		}
		return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
	}
	if latest.Status != model.StatusClosed {
		return nil, status.Errorf(codes.FailedPrecondition, "order in status %s cannot be closed", latest.Status)
	}
	return &shopv1.AdminShopOrderActionReply{
		Ok:        true,
		Duplicate: !changed,
		Reason:    reason,
		Order:     toOrderReply(latest),
	}, nil
}

// AdminRefundOrder 对已扣款/已发货/失败订单执行整单退款，通过 wallet 原始流水反向记账防止凭空退款。
//
// 幂等与重试语义：
//   - 同一 (player_id, biz_id) 重复请求返回同一退款单并继续推进未完成步骤；
//   - 同一订单已有不同 biz_id 的退款单时拒绝，阶段 B 仅支持整单全额退款一次；
//   - 钱包失败时退款单置 failed 且订单恢复到退款前状态，重试时通过 wallet 幂等键补齐；
//   - 退款成功后订单进入 refunded 终态，不归还限购额度，防止“买-退-再买”绕过限购。
func (s *Service) AdminRefundOrder(ctx context.Context, req *shopv1.AdminRefundShopOrderRequest) (*shopv1.ShopRefundReply, error) {
	playerID := req.GetPlayerId()
	orderID := strings.TrimSpace(req.GetOrderId())
	bizID := strings.TrimSpace(req.GetBizId())
	reason := strings.TrimSpace(req.GetReason())
	if playerID <= 0 || orderID == "" || bizID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, order_id and biz_id required")
	}
	if len(bizID) > adminBizIDMaxLen {
		return nil, status.Error(codes.InvalidArgument, "biz_id too long")
	}
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason required")
	}
	if len(reason) > adminReasonMaxLen {
		reason = reason[:adminReasonMaxLen]
	}
	now := time.Now()
	refund, created, err := s.repo.BeginRefund(ctx, playerID, orderID, bizID, func(order *model.Order) (*model.Refund, error) {
		recovery, _ := json.Marshal(map[string]any{
			"mode":                "record_only",
			"previous_status":     order.Status,
			"delivered":           order.Status == model.StatusDelivered,
			"reward_snapshot":     order.RewardJSON,
			"auto_recover_reward": false,
		})
		cost, _ := json.Marshal(map[string]any{
			"currency": order.Currency,
			"price":    order.Price,
			"product":  order.ProductID,
		})
		return &model.Refund{
			RefundID:            "SR" + strconv.FormatInt(s.ids.Next(), 10),
			OrderID:             order.ID,
			PlayerID:            order.PlayerID,
			BizID:               bizID,
			Amount:              order.Price,
			Currency:            order.Currency,
			Status:              model.RefundStatusPending,
			PreviousOrderStatus: order.Status,
			Reason:              reason,
			Operator:            strings.TrimSpace(req.GetOperator()),
			ApprovalID:          strings.TrimSpace(req.GetApprovalId()),
			RewardRecoveryJSON:  string(recovery),
			CostJSON:            string(cost),
			CreatedAt:           now,
			UpdatedAt:           now,
		}, nil
	})
	switch {
	case errors.Is(err, repo.ErrOrderNotFound):
		return nil, status.Error(codes.NotFound, "order not found")
	case errors.Is(err, repo.ErrRefundConflict):
		return nil, status.Error(codes.FailedPrecondition, "order already has another refund request")
	case errors.Is(err, repo.ErrRefundStateConflict):
		return nil, status.Error(codes.FailedPrecondition, "order status does not allow refund")
	case err != nil:
		return nil, errs.Internal(ctx, s.logger, "create refund failed", err)
	}
	if refund.Status == model.RefundStatusCompleted {
		latest, _ := s.repo.GetOrder(ctx, playerID, orderID)
		return buildRefundReply(refund, latest, true, true), nil
	}
	// 原订单在 refunding 中，重新读取以拿到快照价格与币种（已在首次创建时固定）。
	order, err := s.repo.GetOrder(ctx, playerID, orderID)
	if err != nil || order == nil {
		if err == nil {
			err = fmt.Errorf("order %s not found after reload", orderID)
		}
		return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
	}
	// 失败重试时以退款单冻结金额/币种为准，不回读可能已变化的订单字段。
	if refund.Amount > 0 {
		if s.wallet == nil {
			s.failShopRefund(ctx, refund, "wallet service unavailable")
			return nil, status.Error(codes.Unavailable, "wallet service unavailable")
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, werr := s.wallet.Refund(callCtx, &walletv1.RefundRequest{
			PlayerId:        playerID,
			Currency:        refund.Currency,
			OriginalBizType: "shop_purchase",
			OriginalBizId:   "shop:" + orderID,
			RefundBizId:     "shop:" + orderID,
			Amount:          refund.Amount,
		})
		if werr != nil {
			s.failShopRefund(ctx, refund, werr.Error())
			// 保留下游状态码：余额不足/原流水不存在统一为 FailedPrecondition，便于管理端准确审计。
			if st, ok := status.FromError(werr); ok {
				return nil, status.Errorf(st.Code(), "refund wallet: %s", st.Message())
			}
			return nil, status.Error(codes.Unavailable, "refund wallet failed")
		}
	}
	if err := s.repo.CompleteRefund(ctx, playerID, refund.RefundID, orderID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "complete refund failed", err)
	}
	refund.Status = model.RefundStatusCompleted
	refund.ErrorMessage = ""
	latest, err := s.repo.GetOrder(ctx, playerID, orderID)
	if err != nil || latest == nil {
		if err == nil {
			err = fmt.Errorf("order %s not found after reload", orderID)
		}
		return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
	}
	return buildRefundReply(refund, latest, true, !created), nil
}

// failShopRefund 记录退款错误并把订单恢复到退款前状态，方便后续同一 biz_id 重试。
func (s *Service) failShopRefund(ctx context.Context, refund *model.Refund, errMsg string) {
	if err := s.repo.FailRefund(ctx, refund, errMsg); err != nil {
		s.logger.Error("mark shop refund failed",
			zap.String("refund_id", refund.RefundID), zap.Error(err))
	}
	refund.Status = model.RefundStatusFailed
	refund.ErrorMessage = errMsg
}

// buildRefundReply 将退款单与最新订单投影为 proto 响应。
func buildRefundReply(rf *model.Refund, order *model.Order, ok, duplicate bool) *shopv1.ShopRefundReply {
	if rf == nil {
		return &shopv1.ShopRefundReply{Ok: false}
	}
	reply := &shopv1.ShopRefundReply{
		Ok:                 ok,
		Duplicate:          duplicate,
		RefundId:           rf.RefundID,
		OrderId:            rf.OrderID,
		BizId:              rf.BizID,
		Status:             rf.Status,
		Amount:             rf.Amount,
		Currency:           rf.Currency,
		Reason:             rf.Reason,
		RewardRecoveryJson: rf.RewardRecoveryJSON,
		CostJson:           rf.CostJSON,
	}
	if order != nil {
		reply.Order = toOrderReply(order)
	}
	return reply
}
