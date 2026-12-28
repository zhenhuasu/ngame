package service

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/wallet/repo"
)

// newTestService 组装使用独立 SQLite 文件的 wallet 服务。
func newTestService(t *testing.T) *Service {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wallet_svc.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(r, zap.NewNop())
}

// TestRefundRPC 验证 Refund RPC 的参数校验、业务错误码映射与幂等返回。
func TestRefundRPC(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Credit(ctx, &walletv1.CreditRequest{
		PlayerId: 1, Amount: 200, BizType: "topup", BizId: "t1", Currency: "gold",
	}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if _, err := svc.Debit(ctx, &walletv1.DebitRequest{
		PlayerId: 1, Amount: 80, BizType: "shop_purchase", BizId: "shop:o1", Currency: "gold",
	}); err != nil {
		t.Fatalf("debit: %v", err)
	}

	if _, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 0, Currency: "gold", Amount: 80,
		OriginalBizType: "shop_purchase", OriginalBizId: "shop:o1", RefundBizId: "shop:o1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("player_id=0 want InvalidArgument, got %v", err)
	}
	if _, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "silver", Amount: 80,
		OriginalBizType: "shop_purchase", OriginalBizId: "shop:o1", RefundBizId: "shop:o1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad currency want InvalidArgument, got %v", err)
	}
	if _, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "gold", Amount: 80,
		OriginalBizType: "shop_purchase", OriginalBizId: "missing", RefundBizId: "shop:o1",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing original want FailedPrecondition, got %v", err)
	}
	if _, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "gold", Amount: 70,
		OriginalBizType: "shop_purchase", OriginalBizId: "shop:o1", RefundBizId: "shop:o1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("amount mismatch want InvalidArgument, got %v", err)
	}

	reply, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "gold", Amount: 80,
		OriginalBizType: "shop_purchase", OriginalBizId: "shop:o1", RefundBizId: "shop:o1",
	})
	if err != nil || reply.GetBalance() != 200 || reply.GetDuplicate() || reply.GetAmount() != 80 || reply.GetCurrency() != "gold" {
		t.Fatalf("refund reply = %+v err=%v", reply, err)
	}
	reply, err = svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "gold", Amount: 80,
		OriginalBizType: "shop_purchase", OriginalBizId: "shop:o1", RefundBizId: "shop:o1",
	})
	if err != nil || !reply.GetDuplicate() || reply.GetBalance() != 200 {
		t.Fatalf("duplicate refund reply = %+v err=%v", reply, err)
	}

	// 入账流水退款扣回余额；余额不足时返回 FailedPrecondition 而不是 Internal
	if _, err := svc.Debit(ctx, &walletv1.DebitRequest{
		PlayerId: 1, Amount: 150, BizType: "shop_purchase", BizId: "shop:o2", Currency: "gold",
	}); err != nil {
		t.Fatalf("debit o2: %v", err)
	}
	if _, err := svc.Refund(ctx, &walletv1.RefundRequest{
		PlayerId: 1, Currency: "gold", Amount: 200,
		OriginalBizType: "topup", OriginalBizId: "t1", RefundBizId: "topup:t1",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("insufficient refund want FailedPrecondition, got %v", err)
	}
}
