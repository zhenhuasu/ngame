package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	"ngame/internal/admin/model"
)

// fakeShopClient 记录 admin 发往 shop 的管理端请求并返回可注入的响应/错误。
type fakeShopClient struct {
	shopv1.ShopClient
	order       *shopv1.OrderReply
	getOrderErr error
	closeReply  *shopv1.AdminShopOrderActionReply
	closeReqs   []*shopv1.AdminCloseShopOrderRequest
	closeErr    error
	refundReply *shopv1.ShopRefundReply
	refundReqs  []*shopv1.AdminRefundShopOrderRequest
	refundErr   error
}

func (f *fakeShopClient) GetOrder(context.Context, *shopv1.GetOrderRequest, ...grpc.CallOption) (*shopv1.OrderReply, error) {
	if f.getOrderErr != nil {
		return nil, f.getOrderErr
	}
	if f.order != nil {
		return f.order, nil
	}
	return &shopv1.OrderReply{}, nil
}

func (f *fakeShopClient) AdminCloseOrder(_ context.Context, req *shopv1.AdminCloseShopOrderRequest, _ ...grpc.CallOption) (*shopv1.AdminShopOrderActionReply, error) {
	f.closeReqs = append(f.closeReqs, req)
	if f.closeErr != nil {
		return nil, f.closeErr
	}
	if f.closeReply != nil {
		return f.closeReply, nil
	}
	return &shopv1.AdminShopOrderActionReply{Ok: true, Order: &shopv1.OrderReply{OrderId: req.GetOrderId(), Status: "closed", Reason: req.GetReason()}, Reason: req.GetReason()}, nil
}

func (f *fakeShopClient) AdminRefundOrder(_ context.Context, req *shopv1.AdminRefundShopOrderRequest, _ ...grpc.CallOption) (*shopv1.ShopRefundReply, error) {
	f.refundReqs = append(f.refundReqs, req)
	if f.refundErr != nil {
		return nil, f.refundErr
	}
	if f.refundReply != nil {
		return f.refundReply, nil
	}
	return &shopv1.ShopRefundReply{
		Ok: true, RefundId: "SR1", OrderId: req.GetOrderId(), BizId: req.GetBizId(),
		Status: "completed", Amount: 100, Currency: "gold", Reason: req.GetReason(),
		RewardRecoveryJson: `{"mode":"record_only"}`, CostJson: `{"gold":100}`,
		Order: &shopv1.OrderReply{OrderId: req.GetOrderId(), PlayerId: req.GetPlayerId(), Status: "refunded"},
	}, nil
}

// fakePaymentClient 记录 admin 发往 payment 的管理端请求并返回可注入的响应/错误。
type fakePaymentClient struct {
	paymentv1.PaymentClient
	order       *paymentv1.OrderReply
	closeReqs   []*paymentv1.AdminClosePaymentOrderRequest
	closeReply  *paymentv1.AdminPaymentOrderActionReply
	closeErr    error
	refundReqs  []*paymentv1.AdminRefundPaymentOrderRequest
	refundReply *paymentv1.PaymentRefundReply
	refundErr   error
}

func (f *fakePaymentClient) AdminGetOrder(context.Context, *paymentv1.AdminGetPaymentOrderRequest, ...grpc.CallOption) (*paymentv1.OrderReply, error) {
	if f.order != nil {
		return f.order, nil
	}
	return &paymentv1.OrderReply{}, nil
}

func (f *fakePaymentClient) AdminCloseOrder(_ context.Context, req *paymentv1.AdminClosePaymentOrderRequest, _ ...grpc.CallOption) (*paymentv1.AdminPaymentOrderActionReply, error) {
	f.closeReqs = append(f.closeReqs, req)
	if f.closeErr != nil {
		return nil, f.closeErr
	}
	if f.closeReply != nil {
		return f.closeReply, nil
	}
	return &paymentv1.AdminPaymentOrderActionReply{Ok: true, Order: &paymentv1.OrderReply{OrderId: req.GetOrderId(), Status: "closed"}}, nil
}

func (f *fakePaymentClient) AdminRefundOrder(_ context.Context, req *paymentv1.AdminRefundPaymentOrderRequest, _ ...grpc.CallOption) (*paymentv1.PaymentRefundReply, error) {
	f.refundReqs = append(f.refundReqs, req)
	if f.refundErr != nil {
		return nil, f.refundErr
	}
	if f.refundReply != nil {
		return f.refundReply, nil
	}
	return &paymentv1.PaymentRefundReply{
		Ok: true, RefundId: "PR1", OrderId: req.GetOrderId(), BizId: req.GetBizId(),
		Status: "completed", Amount: 600, Reason: req.GetReason(),
		WalletRefunded: true, ChannelRefunded: true, ChannelRefundId: "mock-refund:PR1",
		ItemRecoveryJson: `{"mode":"record_only"}`, ErrorMessage: "",
		Order: &paymentv1.OrderReply{OrderId: req.GetOrderId(), Status: "refunded", ItemId: 1, ItemCount: 2},
	}, nil
}

// fakeConfigAdminClient 记录 admin 发往 config 的发布/回滚请求并返回可注入的响应/错误。
type fakeConfigAdminClient struct {
	configv1.ConfigAdminClient
	publishReqs  []*configv1.AdminPublishConfigRequest
	rollbackReqs []*configv1.AdminRollbackConfigRequest
	err          error
	entryVersion int32
}

func (f *fakeConfigAdminClient) PublishConfig(_ context.Context, req *configv1.AdminPublishConfigRequest, _ ...grpc.CallOption) (*configv1.ConfigEntry, error) {
	f.publishReqs = append(f.publishReqs, req)
	if f.err != nil {
		return nil, f.err
	}
	version := f.entryVersion
	if version == 0 {
		version = 2
	}
	return &configv1.ConfigEntry{
		ConfigType: req.GetConfigType(), ConfigKey: req.GetConfigKey(),
		Version: version, ConfigJson: req.GetConfigJson(), UpdatedAt: time.Now().Unix(),
	}, nil
}

func (f *fakeConfigAdminClient) RollbackConfig(_ context.Context, req *configv1.AdminRollbackConfigRequest, _ ...grpc.CallOption) (*configv1.ConfigEntry, error) {
	f.rollbackReqs = append(f.rollbackReqs, req)
	if f.err != nil {
		return nil, f.err
	}
	version := f.entryVersion
	if version == 0 {
		version = 3
	}
	return &configv1.ConfigEntry{
		ConfigType: req.GetConfigType(), ConfigKey: req.GetConfigKey(),
		Version: version, ConfigJson: `{"rolled_back":true}`, UpdatedAt: time.Now().Unix(),
	}, nil
}

// orchFixture 聚合带下游 fake 客户端与 RBAC 登录会话的测试环境。
type orchFixture struct {
	*testDeps
	shop    *fakeShopClient
	payment *fakePaymentClient
	cfg     *fakeConfigAdminClient
	root    *adminv1.AdminProfile
	review  *adminv1.AdminProfile
}

// newOrchFixture 初始化带 shop/payment/config fake 客户端与审批账号的服务。
func newOrchFixture(t *testing.T) *orchFixture {
	t.Helper()
	d := newTestDeps(t)
	ctx := context.Background()
	shop := &fakeShopClient{}
	pay := &fakePaymentClient{}
	cfg := &fakeConfigAdminClient{}
	d.svc = New(d.repo, d.account, d.player, d.wallet, d.mail, d.inv, zap.NewNop(),
		WithShopClient(shop), WithPaymentClient(pay), WithConfigAdminClient(cfg))
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "root", "root-pass-001"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, root := loginAdmin(t, d, "root", "root-pass-001")
	createAdminWithRole(t, d, root, "reviewer1", "reviewer-pass-1", "reviewer")
	_, reviewer := loginAdmin(t, d, "reviewer1", "reviewer-pass-1")
	return &orchFixture{testDeps: d, shop: shop, payment: pay, cfg: cfg, root: root, review: reviewer}
}

// approveByReviewer 由审批员批准指定审批单。
func (f *orchFixture) approveByReviewer(t *testing.T, approvalID string) {
	t.Helper()
	if _, err := f.svc.ApproveApproval(context.Background(), &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Comment: "ok", Audit: adminMeta(f.review),
	}); err != nil {
		t.Fatalf("approve %s: %v", approvalID, err)
	}
}

// TestShopOrderAdminOrchestration 验证商店订单查询、关单透传与退款默认审批、冻结参数执行和失败重试。
func TestShopOrderAdminOrchestration(t *testing.T) {
	f := newOrchFixture(t)
	ctx := context.Background()
	rootMeta := adminMeta(f.root)

	// 订单查询映射新增字段 biz_id/retry_count
	f.shop.order = &shopv1.OrderReply{
		OrderId: "so-1", PlayerId: 1001, BizId: "biz-so-1", ProductId: "p1",
		Currency: "gold", Price: 100, Status: "created", RetryCount: 2,
	}
	order, err := f.svc.GetShopOrder(ctx, &adminv1.AdminGetShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", Audit: rootMeta,
	})
	if err != nil || order.GetBizId() != "biz-so-1" || order.GetRetryCount() != 2 || order.GetStatus() != "created" {
		t.Fatalf("get shop order = %+v err=%v", order, err)
	}
	if _, err := f.svc.GetShopOrder(ctx, &adminv1.AdminGetShopOrderRequest{OrderId: "so-1", Audit: rootMeta}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing player_id want InvalidArgument, got %v", err)
	}

	// 关单低风险不创建审批，直接透传真实操作人与 request_id；reply reason 为空时回退 order.reason
	f.shop.closeReply = &shopv1.AdminShopOrderActionReply{
		Ok: true, Reason: "", Order: &shopv1.OrderReply{OrderId: "so-1", Status: "closed", Reason: "order reason fallback"},
	}
	closed, err := f.svc.CloseShopOrder(ctx, &adminv1.AdminCloseShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", Reason: "客服关单", Audit: rootMeta,
	})
	if err != nil || !closed.GetOk() || closed.GetReason() != "order reason fallback" {
		t.Fatalf("close shop order = %+v err=%v", closed, err)
	}
	if len(f.shop.closeReqs) != 1 || f.shop.closeReqs[0].GetOperator() != "root" ||
		f.shop.closeReqs[0].GetRequestId() != rootMeta.GetRequestId() {
		t.Fatalf("close shop request = %+v", f.shop.closeReqs)
	}
	var closeAudit model.AuditLog
	if err := f.db.Where("action = ?", "close_shop_order").Order("id DESC").Take(&closeAudit).Error; err != nil {
		t.Fatalf("load close audit: %v", err)
	}
	if closeAudit.Operator != "root" || closeAudit.OperatorID != f.root.GetId() || closeAudit.Result != auditResultSuccess {
		t.Fatalf("close audit = %+v", closeAudit)
	}

	// 退款默认强制审批：未带 approval_id 只创建冻结审批单，不调用 shop
	refundReq := &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: " Fraud ", Audit: rootMeta,
	}
	pending, err := f.svc.RefundShopOrder(ctx, refundReq)
	if err != nil || !pending.GetApprovalRequired() || pending.GetApprovalId() == "" || pending.GetOk() {
		t.Fatalf("shop refund pending = %+v err=%v", pending, err)
	}
	if len(f.shop.refundReqs) != 0 {
		t.Fatalf("pending shop refund must not call shop: %+v", f.shop.refundReqs)
	}
	approvalID := pending.GetApprovalId()
	// 同 biz_id 重试返回同一审批单
	again, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: " Fraud ", Audit: rootMeta,
	})
	if err != nil || again.GetApprovalId() != approvalID {
		t.Fatalf("duplicate shop refund pending = %+v err=%v", again, err)
	}
	// 同 biz_id 改原因被拒绝
	if _, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: "changed", Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("changed payload want FailedPrecondition, got %v", err)
	}
	// 未批准不能执行
	if _, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: " Fraud ", ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("execute pending shop refund want FailedPrecondition, got %v", err)
	}
	// 申请人不能自批；审批员批准
	if _, err := f.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("self approve shop refund want PermissionDenied, got %v", err)
	}
	f.approveByReviewer(t, approvalID)

	// 执行时篡改 reason 不会生效，必须使用审批冻结的 reason
	done, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: "tampered",
		ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !done.GetOk() || done.GetApprovalId() != approvalID || done.GetRefundId() != "SR1" ||
		done.GetRewardRecoveryJson() == "" || done.GetCostJson() == "" || done.GetOrder().GetStatus() != "refunded" {
		t.Fatalf("executed shop refund = %+v err=%v", done, err)
	}
	if len(f.shop.refundReqs) != 1 {
		t.Fatalf("shop refund calls = %d, want 1", len(f.shop.refundReqs))
	}
	sent := f.shop.refundReqs[0]
	if sent.GetPlayerId() != 1001 || sent.GetOrderId() != "so-1" || sent.GetBizId() != "refund-so-1" ||
		sent.GetReason() != "Fraud" || sent.GetOperator() != "root" || sent.GetApprovalId() != approvalID ||
		sent.GetRequestId() != rootMeta.GetRequestId() {
		t.Fatalf("shop refund request = %+v", sent)
	}
	var refundAudit model.AuditLog
	if err := f.db.Where("action = ? AND approval_id = ?", "refund_shop_order", approvalID).Order("id DESC").Take(&refundAudit).Error; err != nil {
		t.Fatalf("load refund audit: %v", err)
	}
	if refundAudit.Operator != "root" || refundAudit.OperatorID != f.root.GetId() || refundAudit.Result != auditResultSuccess {
		t.Fatalf("refund audit = %+v", refundAudit)
	}
	// 已执行审批单重放返回结果快照，不再调用 shop
	replay, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-1", BizId: "refund-so-1", Reason: " Fraud ",
		ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !replay.GetOk() || replay.GetRefundId() != "SR1" || len(f.shop.refundReqs) != 1 {
		t.Fatalf("replay shop refund = %+v err=%v calls=%d", replay, err, len(f.shop.refundReqs))
	}

	// 执行失败保持 approved 并可同 approval_id 重试
	failPending, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-2", BizId: "refund-so-2", Reason: "dup", Audit: rootMeta,
	})
	if err != nil || !failPending.GetApprovalRequired() {
		t.Fatalf("create shop refund 2 = %+v err=%v", failPending, err)
	}
	f.approveByReviewer(t, failPending.GetApprovalId())
	f.shop.refundErr = status.Error(codes.Unavailable, "shop down")
	if _, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-2", BizId: "refund-so-2", Reason: "dup",
		ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("shop down want Unavailable, got %v", err)
	}
	var appr model.Approval
	if err := f.db.Where("approval_id = ?", failPending.GetApprovalId()).Take(&appr).Error; err != nil {
		t.Fatalf("load approval: %v", err)
	}
	if appr.Status != model.ApprovalApproved || appr.ErrorMessage == "" || appr.ResultJSON != "" {
		t.Fatalf("failed approval row = %+v", appr)
	}
	f.shop.refundErr = nil
	if retried, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1001, OrderId: "so-2", BizId: "refund-so-2", Reason: "dup",
		ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); err != nil || !retried.GetOk() {
		t.Fatalf("retry shop refund = %+v err=%v", retried, err)
	}

	// 下游错误透传、参数校验
	f.shop.getOrderErr = status.Error(codes.NotFound, "order not found")
	if _, err := f.svc.GetShopOrder(ctx, &adminv1.AdminGetShopOrderRequest{
		PlayerId: 1001, OrderId: "missing", Audit: rootMeta,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("shop not found want NotFound, got %v", err)
	}
	f.shop.getOrderErr = nil
	if _, err := f.svc.RefundShopOrder(ctx, &adminv1.AdminRefundShopOrderRequest{
		PlayerId: 1, OrderId: "o", BizId: "", Reason: "r", Audit: rootMeta,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing biz_id want InvalidArgument, got %v", err)
	}
}

// TestPaymentOrderAdminOrchestration 验证充值订单查询/关单与退款强制审批、冻结参数、结果投影和重试。
func TestPaymentOrderAdminOrchestration(t *testing.T) {
	f := newOrchFixture(t)
	ctx := context.Background()
	rootMeta := adminMeta(f.root)

	f.payment.order = &paymentv1.OrderReply{
		OrderId: "po-1", PlayerId: 1001, ProductId: "gold_100", Amount: 600, Gold: 100,
		ItemId: 1, ItemCount: 2, Status: "delivered", Channel: "mock",
	}
	order, err := f.svc.GetPaymentOrder(ctx, &adminv1.AdminGetPaymentOrderRequest{OrderId: "po-1", Audit: rootMeta})
	if err != nil || order.GetItemId() != 1 || order.GetItemCount() != 2 || order.GetStatus() != "delivered" {
		t.Fatalf("get payment order = %+v err=%v", order, err)
	}
	if _, err := f.svc.GetPaymentOrder(ctx, &adminv1.AdminGetPaymentOrderRequest{Audit: rootMeta}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing order_id want InvalidArgument, got %v", err)
	}

	// 关单不审批，透传真实操作人
	closed, err := f.svc.ClosePaymentOrder(ctx, &adminv1.AdminClosePaymentOrderRequest{
		OrderId: "po-1", Reason: "未支付关闭", Audit: rootMeta,
	})
	if err != nil || !closed.GetOk() || closed.GetReason() != "未支付关闭" || closed.GetOrder().GetStatus() != "closed" {
		t.Fatalf("close payment order = %+v err=%v", closed, err)
	}
	if len(f.payment.closeReqs) != 1 || f.payment.closeReqs[0].GetOperator() != "root" {
		t.Fatalf("close payment request = %+v", f.payment.closeReqs)
	}
	// 渠道不支持关单时 admin 透传 FailedPrecondition
	f.payment.closeErr = status.Error(codes.FailedPrecondition, "payment channel does not support close")
	if _, err := f.svc.ClosePaymentOrder(ctx, &adminv1.AdminClosePaymentOrderRequest{
		OrderId: "po-2", Reason: "close", Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unsupported channel close want FailedPrecondition, got %v", err)
	}

	// 退款默认强制审批
	pending, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-1", BizId: "refund-po-1", Reason: " chargeback ", Audit: rootMeta,
	})
	if err != nil || !pending.GetApprovalRequired() || pending.GetApprovalId() == "" || len(f.payment.refundReqs) != 0 {
		t.Fatalf("payment refund pending = %+v err=%v reqs=%d", pending, err, len(f.payment.refundReqs))
	}
	approvalID := pending.GetApprovalId()
	f.approveByReviewer(t, approvalID)

	// 执行时传同一订单/biz 但篡改 reason，必须使用冻结 reason
	done, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-1", BizId: "refund-po-1", Reason: "tampered",
		ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !done.GetOk() || !done.GetWalletRefunded() || !done.GetChannelRefunded() ||
		done.GetChannelRefundId() != "mock-refund:PR1" || done.GetItemRecoveryJson() == "" ||
		done.GetApprovalId() != approvalID || done.GetOrder().GetItemId() != 1 || done.GetOrder().GetItemCount() != 2 {
		t.Fatalf("executed payment refund = %+v err=%v", done, err)
	}
	if len(f.payment.refundReqs) != 1 {
		t.Fatalf("payment refund calls = %d, want 1", len(f.payment.refundReqs))
	}
	sent := f.payment.refundReqs[0]
	if sent.GetOrderId() != "po-1" || sent.GetBizId() != "refund-po-1" || sent.GetReason() != "chargeback" ||
		sent.GetOperator() != "root" || sent.GetApprovalId() != approvalID ||
		sent.GetRequestId() != rootMeta.GetRequestId() {
		t.Fatalf("payment refund request = %+v", sent)
	}
	// 重放返回结果快照
	replay, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-1", BizId: "refund-po-1", Reason: " chargeback ",
		ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !replay.GetOk() || replay.GetRefundId() != "PR1" || len(f.payment.refundReqs) != 1 {
		t.Fatalf("replay payment refund = %+v err=%v calls=%d", replay, err, len(f.payment.refundReqs))
	}

	// 执行失败保持 approved 可重试
	failPending, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-2", BizId: "refund-po-2", Reason: "dup", Audit: rootMeta,
	})
	if err != nil || !failPending.GetApprovalRequired() {
		t.Fatalf("create payment refund 2 = %+v err=%v", failPending, err)
	}
	f.approveByReviewer(t, failPending.GetApprovalId())
	f.payment.refundErr = status.Error(codes.FailedPrecondition, "insufficient balance")
	if _, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-2", BizId: "refund-po-2", Reason: "dup",
		ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("payment refund failure want FailedPrecondition, got %v", err)
	}
	var appr model.Approval
	if err := f.db.Where("approval_id = ?", failPending.GetApprovalId()).Take(&appr).Error; err != nil || appr.Status != model.ApprovalApproved || appr.ErrorMessage == "" {
		t.Fatalf("failed payment approval = %+v err=%v", appr, err)
	}
	f.payment.refundErr = nil
	if retried, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "po-2", BizId: "refund-po-2", Reason: "dup",
		ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); err != nil || !retried.GetOk() {
		t.Fatalf("retry payment refund = %+v err=%v", retried, err)
	}

	if _, err := f.svc.RefundPaymentOrder(ctx, &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: "", BizId: "b", Reason: "r", Audit: rootMeta,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing order_id want InvalidArgument, got %v", err)
	}
}

// TestConfigAdminOrchestration 验证配置发布/回滚默认强制审批、稳定 biz_id、冻结内容执行与失败重试。
func TestConfigAdminOrchestration(t *testing.T) {
	f := newOrchFixture(t)
	ctx := context.Background()
	rootMeta := adminMeta(f.root)
	cfgJSON := `{"item_id":1,"name":"新名称","description":"d","effect_json":"{\"gold\":200}","enabled":true}`

	// 发布默认审批：只创建冻结审批单，不调用 config
	pending, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: cfgJSON, ExpectedVersion: 1,
		Reason: "调整效果", Audit: rootMeta,
	})
	if err != nil || !pending.GetApprovalRequired() || pending.GetApprovalId() == "" || len(f.cfg.publishReqs) != 0 {
		t.Fatalf("publish pending = %+v err=%v reqs=%d", pending, err, len(f.cfg.publishReqs))
	}
	approvalID := pending.GetApprovalId()
	// 审批单 biz_id 为 cfg- + 冻结 payload SHA-256 前 40 位；同参数重试幂等
	var appr model.Approval
	if err := f.db.Where("approval_id = ?", approvalID).Take(&appr).Error; err != nil {
		t.Fatalf("load approval: %v", err)
	}
	if appr.Action != actionConfigPublish || len(appr.BizID) != 44 || appr.BizID[:4] != "cfg-" ||
		appr.BizID != "cfg-"+appr.PayloadHash[:40] || appr.PayloadHash != payloadHash(appr.PayloadJSON) {
		t.Fatalf("config approval row = %+v", appr)
	}
	again, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: cfgJSON, ExpectedVersion: 1,
		Reason: "调整效果", Audit: rootMeta,
	})
	if err != nil || again.GetApprovalId() != approvalID {
		t.Fatalf("duplicate publish pending = %+v err=%v", again, err)
	}
	// 参数变化（内容不同）生成新的审批单
	other, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: `{"item_id":1,"name":"另一个","effect_json":"","enabled":true}`,
		ExpectedVersion: 1, Reason: "调整效果", Audit: rootMeta,
	})
	if err != nil || other.GetApprovalId() == approvalID {
		t.Fatalf("changed payload should create new approval: %+v err=%v", other, err)
	}
	// JSON 非法/体积为空提前拒绝
	if _, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: "{", ExpectedVersion: 1, Audit: rootMeta,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid json want InvalidArgument, got %v", err)
	}
	// 未批准不能执行
	if _, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: cfgJSON, ExpectedVersion: 1,
		Reason: "调整效果", ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("execute pending publish want FailedPrecondition, got %v", err)
	}
	f.approveByReviewer(t, approvalID)

	// 执行时传入不同但合法的 config_json/expected_version/reason，必须使用冻结参数
	executed, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1",
		ConfigJson:      `{"item_id":1,"name":"篡改","effect_json":"","enabled":false}`,
		ExpectedVersion: 9, Reason: "tampered", ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !executed.GetOk() || executed.GetApprovalId() != approvalID ||
		executed.GetEntry().GetVersion() != 2 || executed.GetEntry().GetConfigJson() != cfgJSON {
		t.Fatalf("executed publish = %+v err=%v", executed, err)
	}
	if len(f.cfg.publishReqs) != 1 {
		t.Fatalf("config publish calls = %d, want 1", len(f.cfg.publishReqs))
	}
	sent := f.cfg.publishReqs[0]
	if sent.GetConfigType() != "item" || sent.GetConfigKey() != "1" || sent.GetConfigJson() != cfgJSON ||
		sent.GetExpectedVersion() != 1 || sent.GetReason() != "调整效果" ||
		sent.GetOperator() != "root" || sent.GetApprovalId() != approvalID ||
		sent.GetRequestId() != rootMeta.GetRequestId() {
		t.Fatalf("config publish request = %+v", sent)
	}
	// 重放不重复发布
	replay, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: cfgJSON, ExpectedVersion: 1,
		Reason: "调整效果", ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !replay.GetOk() || replay.GetEntry().GetVersion() != 2 || len(f.cfg.publishReqs) != 1 {
		t.Fatalf("replay publish = %+v err=%v calls=%d", replay, err, len(f.cfg.publishReqs))
	}

	// 发布执行失败（如版本冲突 Aborted）保持 approved 可重试
	failPending, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
		ConfigJson:      `{"product_id":"gold_item_box","name":"改名","reward_json":"{}","limit_type":"none"}`,
		ExpectedVersion: 1, Reason: "改名", Audit: rootMeta,
	})
	if err != nil || !failPending.GetApprovalRequired() {
		t.Fatalf("create publish 2 = %+v err=%v", failPending, err)
	}
	f.approveByReviewer(t, failPending.GetApprovalId())
	f.cfg.err = status.Error(codes.Aborted, "config version conflict")
	if _, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
		ConfigJson:      `{"product_id":"gold_item_box","name":"改名","reward_json":"{}","limit_type":"none"}`,
		ExpectedVersion: 1, Reason: "改名", ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("config conflict want Aborted, got %v", err)
	}
	var failedAppr model.Approval
	if err := f.db.Where("approval_id = ?", failPending.GetApprovalId()).Take(&failedAppr).Error; err != nil ||
		failedAppr.Status != model.ApprovalApproved || failedAppr.ErrorMessage == "" {
		t.Fatalf("failed publish approval = %+v err=%v", failedAppr, err)
	}
	f.cfg.err = nil
	if retried, err := f.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
		ConfigJson:      `{"product_id":"gold_item_box","name":"改名","reward_json":"{}","limit_type":"none"}`,
		ExpectedVersion: 1, Reason: "改名", ApprovalId: failPending.GetApprovalId(), Audit: rootMeta,
	}); err != nil || !retried.GetOk() {
		t.Fatalf("retry publish = %+v err=%v", retried, err)
	}

	// 回滚同样默认强制审批，批准后使用冻结的 target_version/expected_version
	rbPending, err := f.svc.RollbackConfig(ctx, &adminv1.AdminRollbackConfigRequest{
		ConfigType: "item", ConfigKey: "1", TargetVersion: 1, ExpectedVersion: 2,
		Reason: "回滚效果", Audit: rootMeta,
	})
	if err != nil || !rbPending.GetApprovalRequired() || rbPending.GetApprovalId() == "" || len(f.cfg.rollbackReqs) != 0 {
		t.Fatalf("rollback pending = %+v err=%v reqs=%d", rbPending, err, len(f.cfg.rollbackReqs))
	}
	f.approveByReviewer(t, rbPending.GetApprovalId())
	rbDone, err := f.svc.RollbackConfig(ctx, &adminv1.AdminRollbackConfigRequest{
		ConfigType: "item", ConfigKey: "1", TargetVersion: 99, ExpectedVersion: 99,
		Reason: "tampered", ApprovalId: rbPending.GetApprovalId(), Audit: rootMeta,
	})
	if err != nil || !rbDone.GetOk() || rbDone.GetApprovalId() != rbPending.GetApprovalId() || rbDone.GetEntry().GetVersion() != 3 {
		t.Fatalf("executed rollback = %+v err=%v", rbDone, err)
	}
	if len(f.cfg.rollbackReqs) != 1 {
		t.Fatalf("config rollback calls = %d, want 1", len(f.cfg.rollbackReqs))
	}
	rbSent := f.cfg.rollbackReqs[0]
	if rbSent.GetTargetVersion() != 1 || rbSent.GetExpectedVersion() != 2 || rbSent.GetReason() != "回滚效果" ||
		rbSent.GetApprovalId() != rbPending.GetApprovalId() || rbSent.GetOperator() != "root" {
		t.Fatalf("config rollback request = %+v", rbSent)
	}
	// 回滚参数非法
	if _, err := f.svc.RollbackConfig(ctx, &adminv1.AdminRollbackConfigRequest{
		ConfigType: "item", ConfigKey: "1", TargetVersion: 0, ExpectedVersion: 2, Audit: rootMeta,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid rollback target want InvalidArgument, got %v", err)
	}

	// 未注入 config 客户端时返回 Unavailable
	bare := newTestDeps(t)
	if _, err := bare.svc.PublishConfig(ctx, &adminv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: cfgJSON, Audit: breakGlassMeta("admin_token"),
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing config client want Unavailable, got %v", err)
	}
}

// TestListRefundsMerged 验证商店/充值退款单合并倒序分页、类型/玩家/订单/状态筛选与权限。
func TestListRefundsMerged(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.db.Exec(`CREATE TABLE shop_refund (
		refund_id TEXT, order_id TEXT, player_id INTEGER, biz_id TEXT, amount INTEGER, currency TEXT,
		status TEXT, previous_order_status TEXT, reason TEXT, operator TEXT, approval_id TEXT,
		reward_recovery_json TEXT, cost_json TEXT, error_message TEXT, created_at DATETIME, updated_at DATETIME
	)`).Error; err != nil {
		t.Fatalf("create shop_refund: %v", err)
	}
	if err := d.db.Exec(`CREATE TABLE payment_refund (
		refund_id TEXT, order_id TEXT, player_id INTEGER, biz_id TEXT, amount INTEGER,
		status TEXT, previous_order_status TEXT, reason TEXT, operator TEXT, approval_id TEXT,
		wallet_refunded BOOLEAN, channel_refunded BOOLEAN, channel_refund_id TEXT,
		item_recovery_json TEXT, error_message TEXT, created_at DATETIME, updated_at DATETIME
	)`).Error; err != nil {
		t.Fatalf("create payment_refund: %v", err)
	}
	now := time.Now()
	insertShop := func(id, order string, player int64, status string, created time.Time) {
		if err := d.db.Exec(`INSERT INTO shop_refund
			(refund_id, order_id, player_id, biz_id, amount, currency, status, reason, operator, created_at, updated_at)
			VALUES (?, ?, ?, ?, 100, 'gold', ?, 'r', 'alice', ?, ?)`,
			id, order, player, "biz-"+id, status, created, created).Error; err != nil {
			t.Fatalf("insert shop refund: %v", err)
		}
	}
	insertPayment := func(id, order string, player int64, status string, created time.Time) {
		if err := d.db.Exec(`INSERT INTO payment_refund
			(refund_id, order_id, player_id, biz_id, amount, status, reason, operator, created_at, updated_at)
			VALUES (?, ?, ?, ?, 600, ?, 'r', 'bob', ?, ?)`,
			id, order, player, "biz-"+id, status, created, created).Error; err != nil {
			t.Fatalf("insert payment refund: %v", err)
		}
	}
	insertShop("SR1", "so-1", 1001, "completed", now.Add(-3*time.Hour))
	insertPayment("PR1", "po-1", 1001, "completed", now.Add(-2*time.Hour))
	insertShop("SR2", "so-2", 1002, "failed", now.Add(-time.Hour))

	meta := breakGlassMeta("admin_token")
	all, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{Audit: meta})
	if err != nil || all.GetTotal() != 3 || len(all.GetRefunds()) != 3 {
		t.Fatalf("list all refunds = %+v err=%v", all, err)
	}
	// 按创建时间倒序合并
	wantOrder := []string{"SR2", "PR1", "SR1"}
	for i, want := range wantOrder {
		if all.GetRefunds()[i].GetRefundId() != want {
			t.Fatalf("refund[%d] = %s, want %s", i, all.GetRefunds()[i].GetRefundId(), want)
		}
	}
	if all.GetRefunds()[1].GetOrderType() != "payment" || all.GetRefunds()[0].GetOrderType() != "shop" {
		t.Fatalf("order type mapping unexpected: %+v", all.GetRefunds())
	}
	// 分页 offset=1 limit=1
	page, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{Limit: 1, Offset: 1, Audit: meta})
	if err != nil || page.GetTotal() != 3 || len(page.GetRefunds()) != 1 || page.GetRefunds()[0].GetRefundId() != "PR1" {
		t.Fatalf("paged refunds = %+v err=%v", page, err)
	}
	// 按类型/玩家/订单/状态筛选
	shopOnly, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{OrderType: "shop", Audit: meta})
	if err != nil || shopOnly.GetTotal() != 2 || len(shopOnly.GetRefunds()) != 2 {
		t.Fatalf("shop refunds = %+v err=%v", shopOnly, err)
	}
	byPlayer, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{PlayerId: 1001, Audit: meta})
	if err != nil || byPlayer.GetTotal() != 2 {
		t.Fatalf("refunds by player = %+v err=%v", byPlayer, err)
	}
	byOrder, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{OrderId: "po-1", Audit: meta})
	if err != nil || len(byOrder.GetRefunds()) != 1 || byOrder.GetRefunds()[0].GetRefundId() != "PR1" ||
		byOrder.GetTotal() != 1 {
		t.Fatalf("refunds by order = %+v err=%v", byOrder, err)
	}
	failed, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{Status: "failed", Audit: meta})
	if err != nil || len(failed.GetRefunds()) != 1 || failed.GetRefunds()[0].GetRefundId() != "SR2" {
		t.Fatalf("failed refunds = %+v err=%v", failed, err)
	}
	// 非法参数
	if _, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{OrderType: "other", Audit: meta}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad order_type want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{PlayerId: -1, Audit: meta}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative player_id want InvalidArgument, got %v", err)
	}
	// 会话权限校验：support 有 order:read 可查，ops 无 order:read 拒绝
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "root", "root-pass-001"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, root := loginAdmin(t, d, "root", "root-pass-001")
	createAdminWithRole(t, d, root, "ops1", "ops-pass-001", "ops")
	_, ops := loginAdmin(t, d, "ops1", "ops-pass-001")
	if _, err := d.svc.ListRefunds(ctx, &adminv1.AdminListRefundsRequest{Audit: adminMeta(ops)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ops list refunds want PermissionDenied, got %v", err)
	}

	// 防止未使用告警：errors 可用于断言返回错误类型
	_ = errors.Is(err, context.Canceled)
}
