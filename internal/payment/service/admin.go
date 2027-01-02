package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	paymentv1 "ngame/api/gen/go/payment/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/payment/channel"
	"ngame/internal/payment/model"
	"ngame/internal/payment/repo"
	"ngame/pkg/grpcx"
	"ngame/pkg/grpcx/errs"
)

const (
	// adminReasonMaxLen 与退款单/订单错误摘要列宽保持一致。
	adminReasonMaxLen = 255
	// adminBizIDMaxLen 限制退款幂等键长度。
	adminBizIDMaxLen = 64
)

// AdminGetOrder 按订单号查询任意玩家充值订单，供管理端客服/财务排查使用。
func (s *Service) AdminGetOrder(ctx context.Context, req *paymentv1.AdminGetPaymentOrderRequest) (*paymentv1.OrderReply, error) {
	orderID := strings.TrimSpace(req.GetOrderId())
	if orderID == "" {
		return nil, status.Error(codes.InvalidArgument, "order_id required")
	}
	o, err := s.repo.GetOrder(ctx, orderID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load order failed", err)
	}
	if o == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	return toPB(o), nil
}

// AdminCloseOrder 关闭未支付充值订单：created → closing → closed，closing 期间拒绝支付回调。
//
// 渠道关单失败时保持 closing 允许重试；渠道未实现关单能力时 fail-closed 返回 FailedPrecondition，
// 不把未关单的订单误标为 closed。重复关单已 closed 订单返回 duplicate=true。
func (s *Service) AdminCloseOrder(ctx context.Context, req *paymentv1.AdminClosePaymentOrderRequest) (*paymentv1.AdminPaymentOrderActionReply, error) {
	orderID := strings.TrimSpace(req.GetOrderId())
	reason := strings.TrimSpace(req.GetReason())
	if orderID == "" {
		return nil, status.Error(codes.InvalidArgument, "order_id required")
	}
	if reason == "" {
		return nil, status.Error(codes.InvalidArgument, "reason required")
	}
	if len(reason) > adminReasonMaxLen {
		reason = reason[:adminReasonMaxLen]
	}
	o, err := s.repo.GetOrder(ctx, orderID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load order failed", err)
	}
	if o == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	if o.Status == model.StatusClosed {
		return &paymentv1.AdminPaymentOrderActionReply{Ok: true, Duplicate: true, Order: toPB(o)}, nil
	}
	if o.Status != model.StatusCreated && o.Status != model.StatusClosing {
		return nil, status.Errorf(codes.FailedPrecondition, "order in status %s cannot be closed", o.Status)
	}
	closer, ok := s.channel.(channel.OrderCloser)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "payment channel does not support close")
	}
	changed := false
	if o.Status == model.StatusCreated {
		changed, err = s.repo.MarkClosing(ctx, orderID)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "mark order closing failed", err)
		}
		if !changed {
			latest, lerr := s.repo.GetOrder(ctx, orderID)
			if lerr != nil || latest == nil {
				if lerr == nil {
					lerr = fmt.Errorf("order %s not found after reload", orderID)
				}
				return nil, errs.Internal(ctx, s.logger, "reload order failed", lerr)
			}
			if latest.Status == model.StatusClosed {
				return &paymentv1.AdminPaymentOrderActionReply{Ok: true, Duplicate: true, Order: toPB(latest)}, nil
			}
			if latest.Status != model.StatusClosing {
				return nil, status.Errorf(codes.FailedPrecondition, "order in status %s cannot be closed", latest.Status)
			}
		}
	}
	if err := closer.CloseOrder(orderID); err != nil {
		// 保持 closing，允许调用方用同一请求重试渠道关单。
		return nil, status.Errorf(codes.Unavailable, "close channel order: %v", err)
	}
	closed, err := s.repo.MarkClosed(ctx, orderID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "mark order closed failed", err)
	}
	latest, err := s.repo.GetOrder(ctx, orderID)
	if err != nil || latest == nil {
		if err == nil {
			err = fmt.Errorf("order %s not found after reload", orderID)
		}
		return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
	}
	if latest.Status != model.StatusClosed {
		return nil, status.Errorf(codes.FailedPrecondition, "order in status %s cannot be closed", latest.Status)
	}
	return &paymentv1.AdminPaymentOrderActionReply{
		Ok:        true,
		Duplicate: !changed && !closed,
		Order:     toPB(latest),
	}, nil
}

// AdminRefundOrder 对 paid/delivered 充值订单执行整单退款。
//
// 顺序固定为“先扣回钱包金币，再请求渠道退款”：
//   - 钱包余额不足或原流水不存在时直接失败并恢复订单原状态，不发起渠道退款；
//   - 钱包扣回成功后若渠道退款失败，保持订单 refunding 且 refund.wallet_refunded=true，
//     同一 biz_id 重试会跳过钱包步骤只重试渠道，避免渠道退了钱但金币没扣回。
//
// 附赠道具默认只记录成本快照不自动回收。
func (s *Service) AdminRefundOrder(ctx context.Context, req *paymentv1.AdminRefundPaymentOrderRequest) (*paymentv1.PaymentRefundReply, error) {
	orderID := strings.TrimSpace(req.GetOrderId())
	bizID := strings.TrimSpace(req.GetBizId())
	reason := strings.TrimSpace(req.GetReason())
	if orderID == "" || bizID == "" {
		return nil, status.Error(codes.InvalidArgument, "order_id and biz_id required")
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
	refunder, ok := s.channel.(channel.OrderRefunder)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "payment channel does not support refund")
	}
	now := time.Now()
	refund, created, err := s.repo.BeginRefund(ctx, orderID, bizID, func(order *model.Order) (*model.Refund, error) {
		itemRecovery, _ := json.Marshal(map[string]any{
			"mode":                "record_only",
			"item_id":             order.ItemID,
			"item_count":          order.ItemCount,
			"auto_recover_reward": false,
		})
		return &model.Refund{
			RefundID:            "PR" + strconv.FormatInt(s.ids.Next(), 10),
			OrderID:             order.ID,
			PlayerID:            order.PlayerID,
			BizID:               bizID,
			Amount:              order.Amount,
			Gold:                order.Gold,
			Status:              model.RefundStatusPending,
			PreviousOrderStatus: order.Status,
			Reason:              reason,
			Operator:            strings.TrimSpace(req.GetOperator()),
			ApprovalID:          strings.TrimSpace(req.GetApprovalId()),
			ItemRecoveryJSON:    string(itemRecovery),
			CreatedAt:           now,
			UpdatedAt:           now,
		}, nil
	})
	switch {
	case errors.Is(err, repo.ErrRefundConflict):
		return nil, status.Error(codes.FailedPrecondition, "order already has another refund request")
	case errors.Is(err, repo.ErrRefundStateConflict):
		return nil, status.Error(codes.FailedPrecondition, "order status does not allow refund")
	case err != nil:
		if strings.Contains(err.Error(), "record not found") {
			return nil, status.Error(codes.NotFound, "order not found")
		}
		return nil, errs.Internal(ctx, s.logger, "create refund failed", err)
	}
	if refund.Status == model.RefundStatusCompleted {
		latest, _ := s.repo.GetOrder(ctx, orderID)
		return buildPaymentRefundReply(refund, latest, true), nil
	}
	// 1. 扣回钱包金币（幂等；refund.WalletRefunded=true 表示已成功扣回可跳过）。
	if !refund.WalletRefunded && refund.Gold > 0 {
		if s.wallet == nil {
			errMsg := "wallet service unavailable"
			_ = s.repo.FailRefund(ctx, refund, errMsg, true)
			return nil, status.Error(codes.Unavailable, errMsg)
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, werr := s.wallet.Refund(callCtx, &walletv1.RefundRequest{
			PlayerId:        refund.PlayerID,
			Currency:        "gold",
			OriginalBizType: "payment",
			OriginalBizId:   orderID,
			RefundBizId:     "payment:" + orderID,
			Amount:          refund.Gold,
		})
		if werr != nil {
			_ = s.repo.FailRefund(ctx, refund, werr.Error(), true)
			if st, ok := status.FromError(werr); ok {
				return nil, status.Errorf(st.Code(), "refund wallet: %s", st.Message())
			}
			return nil, status.Error(codes.Unavailable, "refund wallet failed")
		}
		if err := s.repo.MarkWalletRefunded(ctx, refund.RefundID); err != nil {
			return nil, errs.Internal(ctx, s.logger, "mark wallet refunded failed", err)
		}
		refund.WalletRefunded = true
	}
	// 2. 请求渠道退款；失败保持订单 refunding，重试只补渠道步骤。
	channelRefundID, cerr := refunder.RefundOrder(orderID, refund.RefundID, refund.Amount)
	if cerr != nil {
		_ = s.repo.FailRefund(ctx, refund, cerr.Error(), false)
		return nil, status.Errorf(codes.Unavailable, "refund channel order: %v", cerr)
	}
	if err := s.repo.CompleteRefund(ctx, refund.RefundID, orderID, channelRefundID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "complete refund failed", err)
	}
	refund.Status = model.RefundStatusCompleted
	refund.WalletRefunded = true
	refund.ChannelRefunded = true
	refund.ChannelRefundID = channelRefundID
	refund.ErrorMessage = ""
	latest, err := s.repo.GetOrder(ctx, orderID)
	if err != nil || latest == nil {
		if err == nil {
			err = fmt.Errorf("order %s not found after reload", orderID)
		}
		return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
	}
	return buildPaymentRefundReply(refund, latest, !created), nil
}

// buildPaymentRefundReply 将退款单与订单投影为 proto 响应。
func buildPaymentRefundReply(rf *model.Refund, o *model.Order, duplicate bool) *paymentv1.PaymentRefundReply {
	reply := &paymentv1.PaymentRefundReply{
		Ok:               rf.Status == model.RefundStatusCompleted,
		Duplicate:        duplicate,
		RefundId:         rf.RefundID,
		OrderId:          rf.OrderID,
		BizId:            rf.BizID,
		Status:           rf.Status,
		Amount:           rf.Amount,
		Reason:           rf.Reason,
		WalletRefunded:   rf.WalletRefunded,
		ChannelRefunded:  rf.ChannelRefunded,
		ChannelRefundId:  rf.ChannelRefundID,
		ItemRecoveryJson: rf.ItemRecoveryJSON,
		ErrorMessage:     rf.ErrorMessage,
	}
	if o != nil {
		reply.Order = toPB(o)
	}
	return reply
}
