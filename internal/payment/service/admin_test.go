package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	paymentv1 "ngame/api/gen/go/payment/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/payment/channel"
	"ngame/internal/payment/model"
	"ngame/internal/payment/repo"
	"ngame/pkg/idgen"
)

// controllableChannel 在 Mock 渠道基础上注入关单/退款错误，用于验证失败恢复与重试。
type controllableChannel struct {
	*channel.Mock
	closeErr  error
	refundErr error
	closes    int
	refunds   int
}

// CloseOrder 统计并可按注入错误模拟渠道关单失败。
func (c *controllableChannel) CloseOrder(orderID string) error {
	c.closes++
	if c.closeErr != nil {
		return c.closeErr
	}
	return c.Mock.CloseOrder(orderID)
}

// RefundOrder 统计并可按注入错误模拟渠道退款失败。
func (c *controllableChannel) RefundOrder(orderID, refundID string, amount int64) (string, error) {
	c.refunds++
	if c.refundErr != nil {
		return "", c.refundErr
	}
	return c.Mock.RefundOrder(orderID, refundID, amount)
}

// basicChannel 只实现基础 Channel 接口，用于验证未实现关单/退款能力时 fail-closed。
type basicChannel struct{}

func (basicChannel) Name() string                        { return "basic" }
func (basicChannel) Sign(orderID string, a int64) string { return "sig" }
func (basicChannel) Verify(string, int64, string) error  { return nil }

// fakeWallet 记录退款请求并模拟余额扣回，余额不足返回 FailedPrecondition。
type fakeWallet struct {
	walletv1.WalletClient
	balance   int64
	refunds   []*walletv1.RefundRequest
	err       error
	creditErr error
}

// Credit 记录充值入账，供支付回调测试使用。
func (w *fakeWallet) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	if w.creditErr != nil {
		return nil, w.creditErr
	}
	w.balance += req.GetAmount()
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balance, Currency: "gold"}, nil
}

// Refund 仅对 payment 入账流水扣回金币；余额不足时不扣减并返回 FailedPrecondition。
func (w *fakeWallet) Refund(_ context.Context, req *walletv1.RefundRequest, _ ...grpc.CallOption) (*walletv1.RefundReply, error) {
	w.refunds = append(w.refunds, req)
	if w.err != nil {
		return nil, w.err
	}
	if req.GetOriginalBizType() == "payment" {
		if w.balance < req.GetAmount() {
			return nil, status.Error(codes.FailedPrecondition, "insufficient balance")
		}
		w.balance -= req.GetAmount()
	} else {
		w.balance += req.GetAmount()
	}
	return &walletv1.RefundReply{
		PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(),
		Balance: w.balance, Amount: req.GetAmount(),
	}, nil
}

type paymentFixture struct {
	svc    *Service
	repo   *repo.Repository
	db     *gorm.DB
	ch     channel.Channel
	ctrl   *controllableChannel
	wallet *fakeWallet
	seq    int64
}

// newPaymentFixture 组装独立 SQLite 文件库与内存钱包的 payment 服务。
func newPaymentFixture(t *testing.T, ch channel.Channel, wallet *fakeWallet) *paymentFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "payment.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if ch == nil {
		ch = channel.NewMock("test-secret")
	}
	if wallet == nil {
		wallet = &fakeWallet{balance: 1000}
	}
	seq := int64(1)
	svc := New(r, ch, nil, idgen.NewSnowflake(1), wallet, zap.NewNop())
	// 测试用稳定递增的 ID 生成器，避免依赖时钟与机器号。
	svc.ids = idgen.NewSnowflake(1)
	f := &paymentFixture{svc: svc, repo: r, db: db, ch: ch, wallet: wallet, seq: seq}
	if c, ok := ch.(*controllableChannel); ok {
		f.ctrl = c
	}
	return f
}

// seedOrder 直接写入一笔指定状态的充值订单。
func (f *paymentFixture) seedOrder(t *testing.T, o *model.Order) {
	t.Helper()
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now()
	}
	if o.UpdatedAt.IsZero() {
		o.UpdatedAt = o.CreatedAt
	}
	if err := f.db.Create(o).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
}

// getRefund 按订单号读取退款单，测试直接查表避免依赖额外仓储方法。
func (f *paymentFixture) getRefund(orderID string) (*model.Refund, error) {
	var rf model.Refund
	err := f.db.Where("order_id = ?", orderID).Take(&rf).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

// TestAdminCloseOrder 验证关单状态机、渠道失败保持 closing、重复关单幂等与 fail-closed。
func TestAdminCloseOrder(t *testing.T) {
	ctrl := &controllableChannel{Mock: channel.NewMock("test-secret")}
	f := newPaymentFixture(t, ctrl, nil)
	ctx := context.Background()
	f.seedOrder(t, &model.Order{ID: "P1", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusCreated, Channel: "mock"})

	// 渠道关单失败：订单保持 closing，不误标 closed
	ctrl.closeErr = errors.New("channel timeout")
	_, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P1", Reason: "user cancel"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("channel close failure want Unavailable, got %v", err)
	}
	o, _ := f.repo.GetOrder(ctx, "P1")
	if o.Status != model.StatusClosing {
		t.Fatalf("order should stay closing after channel failure: %s", o.Status)
	}
	// closing 期间拒绝支付回调推进
	notify, err := f.svc.Notify(ctx, &paymentv1.NotifyRequest{
		OrderId: "P1", Amount: 600, Signature: channel.NewMock("test-secret").Sign("P1", 600),
	})
	if err != nil || notify.GetOk() || notify.GetStatus() != model.StatusClosing {
		t.Fatalf("notify during closing = %+v err=%v", notify, err)
	}

	// 渠道恢复后重试成功
	ctrl.closeErr = nil
	reply, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P1", Reason: "user cancel"})
	if err != nil || !reply.GetOk() || reply.GetDuplicate() || reply.GetOrder().GetStatus() != model.StatusClosed {
		t.Fatalf("close reply = %+v err=%v", reply, err)
	}
	again, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P1", Reason: "again"})
	if err != nil || !again.GetOk() || !again.GetDuplicate() {
		t.Fatalf("duplicate close reply = %+v err=%v", again, err)
	}

	// paid 订单不能关单
	f.seedOrder(t, &model.Order{ID: "P2", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusPaid, Channel: "mock"})
	if _, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P2", Reason: "x"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("paid close want FailedPrecondition, got %v", err)
	}
	if _, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P1"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty reason want InvalidArgument, got %v", err)
	}
	if _, err := f.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "missing", Reason: "x"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing order want NotFound, got %v", err)
	}

	// 未实现 OrderCloser 的渠道 fail-closed
	bf := newPaymentFixture(t, basicChannel{}, nil)
	bf.seedOrder(t, &model.Order{ID: "P3", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusCreated, Channel: "basic"})
	if _, err := bf.svc.AdminCloseOrder(ctx, &paymentv1.AdminClosePaymentOrderRequest{OrderId: "P3", Reason: "x"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unsupported channel close want FailedPrecondition, got %v", err)
	}
	o, _ = bf.repo.GetOrder(ctx, "P3")
	if o.Status != model.StatusCreated {
		t.Fatalf("unsupported channel must not change status: %s", o.Status)
	}
}

// TestAdminRefundOrderLifecycle 验证退款成功、钱包扣回、渠道流水、幂等与状态投影。
func TestAdminRefundOrderLifecycle(t *testing.T) {
	ctrl := &controllableChannel{Mock: channel.NewMock("test-secret")}
	f := newPaymentFixture(t, ctrl, &fakeWallet{balance: 100})
	ctx := context.Background()
	f.seedOrder(t, &model.Order{
		ID: "P10", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100,
		ItemID: 1, ItemCount: 2, Status: model.StatusDelivered, Channel: "mock",
	})

	reply, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P10", BizId: "refund-1", Reason: "chargeback", Operator: "alice", ApprovalId: "AP10",
	})
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if !reply.GetOk() || reply.GetDuplicate() || reply.GetStatus() != model.RefundStatusCompleted ||
		reply.GetAmount() != 600 || !reply.GetWalletRefunded() || !reply.GetChannelRefunded() ||
		reply.GetChannelRefundId() == "" || reply.GetItemRecoveryJson() == "" ||
		reply.GetOrder().GetStatus() != model.StatusRefunded ||
		reply.GetOrder().GetItemId() != 1 || reply.GetOrder().GetItemCount() != 2 {
		t.Fatalf("refund reply = %+v", reply)
	}
	if len(f.wallet.refunds) != 1 {
		t.Fatalf("wallet refund calls = %d", len(f.wallet.refunds))
	}
	wr := f.wallet.refunds[0]
	if wr.GetOriginalBizType() != "payment" || wr.GetOriginalBizId() != "P10" ||
		wr.GetRefundBizId() != "payment:P10" || wr.GetAmount() != 100 || wr.GetCurrency() != "gold" {
		t.Fatalf("wallet refund request = %+v", wr)
	}
	if f.wallet.balance != 0 {
		t.Fatalf("wallet balance after refund = %d, want 0", f.wallet.balance)
	}
	rf, _ := f.getRefund("P10")
	if rf == nil || rf.Operator != "alice" || rf.ApprovalID != "AP10" ||
		rf.PreviousOrderStatus != model.StatusDelivered || !rf.WalletRefunded || !rf.ChannelRefunded {
		t.Fatalf("refund record = %+v", rf)
	}

	// 已完成退款：同 biz_id 幂等返回，不重复扣钱包或调用渠道
	again, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P10", BizId: "refund-1", Reason: "chargeback",
	})
	if err != nil || !again.GetOk() || !again.GetDuplicate() || len(f.wallet.refunds) != 1 || ctrl.refunds != 1 {
		t.Fatalf("duplicate refund = %+v err=%v wallet=%d channel=%d", again, err, len(f.wallet.refunds), ctrl.refunds)
	}
	// 不同 biz_id 退同一订单拒绝
	if _, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P10", BizId: "refund-2", Reason: "again",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second refund want FailedPrecondition, got %v", err)
	}
	// 退款后支付回调不得推进
	notify, err := f.svc.Notify(ctx, &paymentv1.NotifyRequest{
		OrderId: "P10", Amount: 600, Signature: channel.NewMock("test-secret").Sign("P10", 600),
	})
	if err != nil || notify.GetOk() || notify.GetStatus() != model.StatusRefunded {
		t.Fatalf("notify on refunded order = %+v err=%v", notify, err)
	}
}

// TestAdminRefundWalletFailureRestoresOrder 验证钱包余额不足不发起渠道退款、恢复原状态且不产生负余额。
func TestAdminRefundWalletFailureRestoresOrder(t *testing.T) {
	ctrl := &controllableChannel{Mock: channel.NewMock("test-secret")}
	f := newPaymentFixture(t, ctrl, &fakeWallet{balance: 30})
	ctx := context.Background()
	f.seedOrder(t, &model.Order{
		ID: "P20", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100,
		ItemID: 1, ItemCount: 1, Status: model.StatusPaid, Channel: "mock",
	})

	_, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P20", BizId: "refund-20", Reason: "chargeback",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("insufficient wallet want FailedPrecondition, got %v", err)
	}
	o, _ := f.repo.GetOrder(ctx, "P20")
	if o.Status != model.StatusPaid {
		t.Fatalf("order should restore paid, got %s", o.Status)
	}
	rf, _ := f.getRefund("P20")
	if rf == nil || rf.Status != model.RefundStatusFailed || rf.WalletRefunded || rf.ChannelRefunded || rf.ErrorMessage == "" {
		t.Fatalf("failed refund record = %+v", rf)
	}
	if ctrl.refunds != 0 || f.wallet.balance != 30 {
		t.Fatalf("channel refunds=%d balance=%d, want 0 and 30", ctrl.refunds, f.wallet.balance)
	}

	// 余额补足后同 biz_id 重试，重新占用 refunding 并完成退款
	f.wallet.balance = 100
	reply, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P20", BizId: "refund-20", Reason: "chargeback",
	})
	if err != nil || !reply.GetOk() || reply.GetStatus() != model.RefundStatusCompleted || !reply.GetDuplicate() {
		t.Fatalf("retry refund reply=%+v err=%v", reply, err)
	}
	o, _ = f.repo.GetOrder(ctx, "P20")
	if o.Status != model.StatusRefunded {
		t.Fatalf("order after retry = %s", o.Status)
	}
	if f.wallet.balance != 0 || ctrl.refunds != 1 {
		t.Fatalf("balance=%d channel refunds=%d", f.wallet.balance, ctrl.refunds)
	}
}

// TestAdminRefundChannelFailureOnlyRetriesChannel 验证钱包已扣回而渠道失败时，重试只补渠道步骤不重复扣回金币。
func TestAdminRefundChannelFailureOnlyRetriesChannel(t *testing.T) {
	ctrl := &controllableChannel{Mock: channel.NewMock("test-secret"), refundErr: errors.New("channel busy")}
	f := newPaymentFixture(t, ctrl, &fakeWallet{balance: 100})
	ctx := context.Background()
	f.seedOrder(t, &model.Order{
		ID: "P30", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100,
		ItemID: 1, ItemCount: 1, Status: model.StatusDelivered, Channel: "mock",
	})

	_, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P30", BizId: "refund-30", Reason: "chargeback",
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("channel failure want Unavailable, got %v", err)
	}
	o, _ := f.repo.GetOrder(ctx, "P30")
	if o.Status != model.StatusRefunding {
		t.Fatalf("order should stay refunding after channel failure: %s", o.Status)
	}
	rf, _ := f.getRefund("P30")
	if rf == nil || rf.Status != model.RefundStatusFailed || !rf.WalletRefunded || rf.ChannelRefunded {
		t.Fatalf("refund record = %+v", rf)
	}
	if len(f.wallet.refunds) != 1 || f.wallet.balance != 0 {
		t.Fatalf("wallet refunds=%d balance=%d", len(f.wallet.refunds), f.wallet.balance)
	}

	// 重试：钱包步骤跳过，仅重试渠道
	ctrl.refundErr = nil
	reply, err := f.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P30", BizId: "refund-30", Reason: "chargeback",
	})
	if err != nil || !reply.GetOk() || reply.GetStatus() != model.RefundStatusCompleted || !reply.GetChannelRefunded() {
		t.Fatalf("retry reply = %+v err=%v", reply, err)
	}
	if len(f.wallet.refunds) != 1 || ctrl.refunds != 2 {
		t.Fatalf("wallet calls=%d channel calls=%d, want 1 and 2", len(f.wallet.refunds), ctrl.refunds)
	}
	o, _ = f.repo.GetOrder(ctx, "P30")
	if o.Status != model.StatusRefunded {
		t.Fatalf("order after retry = %s", o.Status)
	}
}

// TestAdminRefundOrderValidationAndUnsupportedChannel 验证参数校验、状态限制与未实现退款渠道 fail-closed。
func TestAdminRefundOrderValidationAndUnsupportedChannel(t *testing.T) {
	ctrl := &controllableChannel{Mock: channel.NewMock("test-secret")}
	f := newPaymentFixture(t, ctrl, &fakeWallet{balance: 100})
	ctx := context.Background()
	f.seedOrder(t, &model.Order{ID: "P40", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusCreated, Channel: "mock"})
	f.seedOrder(t, &model.Order{ID: "P41", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusDelivered, Channel: "mock"})

	cases := []struct {
		name string
		req  *paymentv1.AdminRefundPaymentOrderRequest
		code codes.Code
	}{
		{"empty order", &paymentv1.AdminRefundPaymentOrderRequest{BizId: "b", Reason: "r"}, codes.InvalidArgument},
		{"empty biz", &paymentv1.AdminRefundPaymentOrderRequest{OrderId: "P41", Reason: "r"}, codes.InvalidArgument},
		{"empty reason", &paymentv1.AdminRefundPaymentOrderRequest{OrderId: "P41", BizId: "b"}, codes.InvalidArgument},
		{"missing order", &paymentv1.AdminRefundPaymentOrderRequest{OrderId: "missing", BizId: "b", Reason: "r"}, codes.NotFound},
		{"created order", &paymentv1.AdminRefundPaymentOrderRequest{OrderId: "P40", BizId: "b", Reason: "r"}, codes.FailedPrecondition},
	}
	for _, tc := range cases {
		if _, err := f.svc.AdminRefundOrder(ctx, tc.req); status.Code(err) != tc.code {
			t.Fatalf("%s: want %v, got %v", tc.name, tc.code, err)
		}
	}

	bf := newPaymentFixture(t, basicChannel{}, &fakeWallet{balance: 100})
	bf.seedOrder(t, &model.Order{ID: "P42", PlayerID: 1, ProductID: "gold_100", Amount: 600, Gold: 100, Status: model.StatusDelivered, Channel: "basic"})
	if _, err := bf.svc.AdminRefundOrder(ctx, &paymentv1.AdminRefundPaymentOrderRequest{
		OrderId: "P42", BizId: "b42", Reason: "r",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unsupported channel refund want FailedPrecondition, got %v", err)
	}
	o, _ := bf.repo.GetOrder(ctx, "P42")
	if o.Status != model.StatusDelivered {
		t.Fatalf("unsupported channel must not change order status: %s", o.Status)
	}

	// AdminGetOrder 可按订单号跨玩家查询并返回附赠道具字段
	got, err := f.svc.AdminGetOrder(ctx, &paymentv1.AdminGetPaymentOrderRequest{OrderId: "P41"})
	if err != nil || got.GetOrderId() != "P41" || got.GetItemId() != 0 || got.GetItemCount() != 0 {
		t.Fatalf("admin get order = %+v err=%v", got, err)
	}
	if _, err := f.svc.AdminGetOrder(ctx, &paymentv1.AdminGetPaymentOrderRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty order id want InvalidArgument, got %v", err)
	}
	if _, err := f.svc.AdminGetOrder(ctx, &paymentv1.AdminGetPaymentOrderRequest{OrderId: "missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing order want NotFound, got %v", err)
	}
}
