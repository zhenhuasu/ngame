package service

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	shopv1 "ngame/api/gen/go/shop/v1"
	"ngame/internal/shop/model"
)

// seedOrder 直接通过仓储写入一笔订单并可选占用限购额度，供管理端关单/退款测试准备状态。
func seedOrder(t *testing.T, f *shopFixture, order *model.Order, limited bool) {
	t.Helper()
	if order.CreatedAt.IsZero() {
		order.CreatedAt = time.Now()
	}
	if order.UpdatedAt.IsZero() {
		order.UpdatedAt = order.CreatedAt
	}
	if limited && order.LimitPeriod != "" {
		order.Status = model.StatusCreated
		if _, _, err := f.repo.ReserveAndCreateOrder(context.Background(), order, true, 10); err != nil {
			t.Fatalf("reserve order: %v", err)
		}
		return
	}
	if err := f.db.Create(order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
}

// TestAdminCloseOrder 验证关单只允许 created，成功归还限购且重复关单幂等。
func TestAdminCloseOrder(t *testing.T) {
	f := newShopFixture(t, nil)
	ctx := context.Background()
	o := &model.Order{
		ID: "o1", PlayerID: 1, BizID: "b1", ProductID: "p1", Currency: "gold",
		Price: 100, RewardJSON: "{}", LimitPeriod: "daily:2026-12-27",
	}
	seedOrder(t, f, o, true)

	reply, err := f.svc.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
		PlayerId: 1, OrderId: "o1", Reason: "user request", Operator: "alice",
	})
	if err != nil || !reply.GetOk() || reply.GetDuplicate() || reply.GetReason() != "user request" {
		t.Fatalf("close order reply=%+v err=%v", reply, err)
	}
	if reply.GetOrder().GetStatus() != model.StatusClosed || reply.GetOrder().GetReason() != "user request" ||
		reply.GetOrder().GetBizId() != "b1" {
		t.Fatalf("closed order = %+v", reply.GetOrder())
	}
	limits, _ := f.repo.ListUsedLimits(ctx, 1)
	if len(limits) != 1 || limits[0].Used != 0 {
		t.Fatalf("limit should be released: %+v", limits)
	}

	again, err := f.svc.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
		PlayerId: 1, OrderId: "o1", Reason: "duplicate",
	})
	if err != nil || !again.GetOk() || !again.GetDuplicate() || again.GetReason() != "user request" {
		t.Fatalf("duplicate close reply=%+v err=%v", again, err)
	}
	limits, _ = f.repo.ListUsedLimits(ctx, 1)
	if len(limits) != 1 || limits[0].Used != 0 {
		t.Fatalf("duplicate close must not release twice: %+v", limits)
	}

	// charging / delivered 不允许关单
	for _, st := range []string{model.StatusCharging, model.StatusCharged, model.StatusDelivered, model.StatusRefunding} {
		id := "o-" + st
		seedOrder(t, f, &model.Order{
			ID: id, PlayerID: 2, BizID: "b-" + st, ProductID: "p1", Currency: "gold",
			Price: 10, RewardJSON: "{}", Status: st,
		}, false)
		_, err := f.svc.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
			PlayerId: 2, OrderId: id, Reason: "close",
		})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("status %s close want FailedPrecondition, got %v", st, err)
		}
	}
	if _, err := f.svc.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
		PlayerId: 1, OrderId: "missing", Reason: "x",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing order want NotFound, got %v", err)
	}
	if _, err := f.svc.AdminCloseOrder(ctx, &shopv1.AdminCloseShopOrderRequest{
		PlayerId: 1, OrderId: "o1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing reason want InvalidArgument, got %v", err)
	}
}

// TestAdminRefundOrderLifecycle 验证退款成功、幂等、成本快照与不归还限购。
func TestAdminRefundOrderLifecycle(t *testing.T) {
	f := newShopFixture(t, nil)
	ctx := context.Background()
	o := &model.Order{
		ID: "r1", PlayerID: 1, BizID: "b1", ProductID: "p1", Currency: "gold",
		Price: 100, RewardJSON: `{"gold":10,"items":[{"item_id":1,"count":1}]}`,
		LimitPeriod: "daily:2026-12-27",
	}
	seedOrder(t, f, o, true)
	// 模拟已完成扣款与发货：限购保持占用 1，订单状态 delivered
	if err := f.db.Model(&model.Order{}).Where("id = ?", "r1").
		Updates(map[string]any{"status": model.StatusDelivered}).Error; err != nil {
		t.Fatalf("mark delivered: %v", err)
	}

	reply, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r1", BizId: "refund-1", Reason: "fraud", Operator: "alice", ApprovalId: "AP1",
	})
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if !reply.GetOk() || reply.GetStatus() != model.RefundStatusCompleted || reply.GetAmount() != 100 ||
		reply.GetCurrency() != "gold" || reply.GetReason() != "fraud" ||
		reply.GetOrder().GetStatus() != model.StatusRefunded ||
		reply.GetRewardRecoveryJson() == "" || reply.GetCostJson() == "" {
		t.Fatalf("refund reply = %+v", reply)
	}
	if len(f.wallet.refunds) != 1 {
		t.Fatalf("wallet refund calls = %d, want 1", len(f.wallet.refunds))
	}
	wr := f.wallet.refunds[0]
	if wr.GetOriginalBizType() != "shop_purchase" || wr.GetOriginalBizId() != "shop:r1" ||
		wr.GetRefundBizId() != "shop:r1" || wr.GetAmount() != 100 || wr.GetCurrency() != "gold" {
		t.Fatalf("wallet refund request = %+v", wr)
	}
	// 退款不归还限购，防止买-退-再买绕过
	limits, _ := f.repo.ListUsedLimits(ctx, 1)
	if len(limits) != 1 || limits[0].Used != 1 {
		t.Fatalf("limit must stay used after refund: %+v", limits)
	}
	rf, _ := f.repo.GetRefundByOrder(ctx, 1, "r1")
	if rf == nil || rf.Operator != "alice" || rf.ApprovalID != "AP1" ||
		rf.PreviousOrderStatus != model.StatusDelivered {
		t.Fatalf("refund record = %+v", rf)
	}

	// 同 biz_id 重试：已完成直接返回重复结果，不再调用钱包
	again, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r1", BizId: "refund-1", Reason: "fraud",
	})
	if err != nil || !again.GetOk() || !again.GetDuplicate() || len(f.wallet.refunds) != 1 {
		t.Fatalf("duplicate refund reply=%+v err=%v calls=%d", again, err, len(f.wallet.refunds))
	}
	// 不同 biz_id 再次退款同一订单拒绝
	if _, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r1", BizId: "refund-2", Reason: "again",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second refund want FailedPrecondition, got %v", err)
	}
}

// TestAdminRefundOrderWalletFailureAndRetry 验证钱包失败恢复订单原状态，同 biz_id 重试可补齐。
func TestAdminRefundOrderWalletFailureAndRetry(t *testing.T) {
	f := newShopFixture(t, nil)
	ctx := context.Background()
	seedOrder(t, f, &model.Order{
		ID: "r2", PlayerID: 1, BizID: "b2", ProductID: "p1", Currency: "diamond",
		Price: 50, RewardJSON: "{}", Status: model.StatusFailed,
	}, false)
	f.wallet.refundErr = status.Error(codes.FailedPrecondition, "insufficient diamond balance")

	_, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r2", BizId: "refund-fail", Reason: "reverse",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("wallet failure want FailedPrecondition, got %v", err)
	}
	order, _ := f.repo.GetOrder(ctx, 1, "r2")
	if order.Status != model.StatusFailed || order.Reason == "" {
		t.Fatalf("order should restore previous status: %+v", order)
	}
	rf, _ := f.repo.GetRefundByOrder(ctx, 1, "r2")
	if rf == nil || rf.Status != model.RefundStatusFailed || rf.ErrorMessage == "" ||
		rf.PreviousOrderStatus != model.StatusFailed {
		t.Fatalf("failed refund record = %+v", rf)
	}

	f.wallet.refundErr = nil
	reply, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r2", BizId: "refund-fail", Reason: "reverse",
	})
	if err != nil || !reply.GetOk() || reply.GetStatus() != model.RefundStatusCompleted {
		t.Fatalf("retry refund reply=%+v err=%v", reply, err)
	}
	// 首次失败后重试命中已有退款单，因此 duplicate=!created=true
	if !reply.GetDuplicate() {
		t.Fatalf("retry refund should be duplicate: %+v", reply)
	}
	order, _ = f.repo.GetOrder(ctx, 1, "r2")
	if order.Status != model.StatusRefunded {
		t.Fatalf("order status after retry = %s", order.Status)
	}
	if len(f.wallet.refunds) != 2 || f.wallet.refunds[0].GetRefundBizId() != "shop:r2" ||
		f.wallet.refunds[1].GetRefundBizId() != "shop:r2" {
		t.Fatalf("wallet refund calls = %+v", f.wallet.refunds)
	}

	// 不存在 / 状态不允许退款
	if _, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "missing", BizId: "x", Reason: "x",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing order want NotFound, got %v", err)
	}
	seedOrder(t, f, &model.Order{
		ID: "r3", PlayerID: 1, BizID: "b3", ProductID: "p1", Currency: "gold",
		Price: 10, RewardJSON: "{}", Status: model.StatusCreated,
	}, false)
	if _, err := f.svc.AdminRefundOrder(ctx, &shopv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "r3", BizId: "x3", Reason: "x",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("created order refund want FailedPrecondition, got %v", err)
	}
}
