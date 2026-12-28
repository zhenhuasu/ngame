package repo

import (
	"context"
	"errors"
	"testing"
)

// TestRefundOriginalDebitAndCredit 验证退款按原流水方向反向记账：
// 原扣款退回余额，原入账扣回余额，且退款流水写入 biz_type=refund。
func TestRefundOriginalDebitAndCredit(t *testing.T) {
	db := memDB(t)
	r := New(db)
	ctx := context.Background()

	if _, _, err := r.Credit(ctx, 1, 100, "topup", "t1", "gold"); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if _, _, err := r.Debit(ctx, 1, 30, "shop_purchase", "shop:o1", "gold"); err != nil {
		t.Fatalf("debit: %v", err)
	}

	bal, dup, err := r.Refund(ctx, 1, "shop_purchase", "shop:o1", "shop:o1", 30, "gold")
	if err != nil || dup || bal != 100 {
		t.Fatalf("refund debit: bal=%d dup=%v err=%v", bal, dup, err)
	}
	// 同退款号幂等，不重复退钱
	bal, dup, err = r.Refund(ctx, 1, "shop_purchase", "shop:o1", "shop:o1", 30, "gold")
	if err != nil || !dup || bal != 100 {
		t.Fatalf("duplicate refund: bal=%d dup=%v err=%v", bal, dup, err)
	}
	var ledger struct {
		Amount  int64  `gorm:"column:amount"`
		BizType string `gorm:"column:biz_type"`
		Balance int64  `gorm:"column:balance_after"`
	}
	if err := db.Table("gold_ledger").
		Select("amount, biz_type, balance_after").
		Where("player_id = ? AND biz_type = ? AND biz_id = ?", 1, "refund", "shop:o1").
		Take(&ledger).Error; err != nil {
		t.Fatalf("load refund ledger: %v", err)
	}
	if ledger.Amount != 30 || ledger.BizType != "refund" || ledger.Balance != 100 {
		t.Fatalf("refund ledger = %+v", ledger)
	}

	// 原入账退款是反向扣回，余额不足时必须整体回滚且不留退款流水
	if _, _, err := r.Refund(ctx, 1, "topup", "t1", "topup:t1", 100, "gold"); err != nil {
		t.Fatalf("refund credit: %v", err)
	}
	if got, err := r.GetBalance(ctx, 1, "gold"); err != nil || got != 0 {
		t.Fatalf("balance after credit refund = %d err=%v", got, err)
	}
	// 再次充值后原入账退款重放仍幂等
	if _, _, err := r.Credit(ctx, 1, 20, "topup", "t2", "gold"); err != nil {
		t.Fatalf("credit t2: %v", err)
	}
	if bal, dup, err := r.Refund(ctx, 1, "topup", "t1", "topup:t1", 100, "gold"); err != nil || !dup || bal != 20 {
		t.Fatalf("duplicate credit refund: bal=%d dup=%v err=%v", bal, dup, err)
	}

	// 余额不足：不允许出现负余额
	if _, _, err := r.Debit(ctx, 1, 15, "shop_purchase", "shop:o2", "gold"); err != nil {
		t.Fatalf("debit o2: %v", err)
	}
	if _, _, err := r.Credit(ctx, 2, 10, "topup", "t3", "gold"); err != nil {
		t.Fatalf("credit player2: %v", err)
	}
	if _, _, err := r.Debit(ctx, 2, 5, "shop_purchase", "shop:o3", "gold"); err != nil {
		t.Fatalf("debit player2: %v", err)
	}
	// player2 余额 5，尝试退回 10 元原入账（t3 的 10）会取出 10 导致负余额 -> 拒绝
	if _, _, err := r.Refund(ctx, 2, "topup", "t3", "topup:t3", 10, "gold"); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expect insufficient, got %v", err)
	}
	if got, err := r.GetBalance(ctx, 2, "gold"); err != nil || got != 5 {
		t.Fatalf("balance must remain 5: got=%d err=%v", got, err)
	}
	var cnt int64
	if err := db.Table("gold_ledger").Where("player_id = ? AND biz_id = ?", 2, "topup:t3").Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("failed refund should not write ledger: cnt=%d err=%v", cnt, err)
	}
}

// TestRefundValidation 验证原流水不存在、金额不匹配与币种隔离。
func TestRefundValidation(t *testing.T) {
	db := memDB(t)
	r := New(db)
	ctx := context.Background()

	if _, _, err := r.Credit(ctx, 1, 100, "topup", "d1", "diamond"); err != nil {
		t.Fatalf("credit diamond: %v", err)
	}
	if _, _, err := r.Refund(ctx, 1, "topup", "missing", "refund:x", 100, "diamond"); !errors.Is(err, ErrOriginalNotFound) {
		t.Fatalf("expect original not found, got %v", err)
	}
	if _, _, err := r.Refund(ctx, 1, "topup", "d1", "refund:d1", 50, "diamond"); !errors.Is(err, ErrRefundAmountMismatch) {
		t.Fatalf("expect amount mismatch, got %v", err)
	}
	// 币种隔离：金币账本里找不到该钻石流水
	if _, _, err := r.Refund(ctx, 1, "topup", "d1", "refund:d1", 100, "gold"); !errors.Is(err, ErrOriginalNotFound) {
		t.Fatalf("expect original not found in gold ledger, got %v", err)
	}
	if _, _, err := r.Refund(ctx, 1, "topup", "d1", "refund:d1", 0, "diamond"); err == nil {
		t.Fatal("zero amount must fail")
	}
}

// TestRefundDiamond 验证钻石退款独立记账且不影响金币。
func TestRefundDiamond(t *testing.T) {
	db := memDB(t)
	r := New(db)
	ctx := context.Background()
	if _, _, err := r.Credit(ctx, 1, 10, "topup", "g1", "gold"); err != nil {
		t.Fatalf("credit gold: %v", err)
	}
	if _, _, err := r.Credit(ctx, 1, 50, "topup", "d1", "diamond"); err != nil {
		t.Fatalf("credit diamond: %v", err)
	}
	if _, _, err := r.Debit(ctx, 1, 20, "shop_purchase", "shop:o1", "diamond"); err != nil {
		t.Fatalf("debit diamond: %v", err)
	}
	if bal, dup, err := r.Refund(ctx, 1, "shop_purchase", "shop:o1", "shop:o1", 20, "diamond"); err != nil || dup || bal != 50 {
		t.Fatalf("refund diamond: bal=%d dup=%v err=%v", bal, dup, err)
	}
	if got, err := r.GetBalance(ctx, 1, "gold"); err != nil || got != 10 {
		t.Fatalf("gold must be untouched: got=%d err=%v", got, err)
	}
	var cnt int64
	if err := db.Table("gold_ledger").Where("biz_type = ?", "refund").Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("diamond refund leaked into gold ledger: cnt=%d err=%v", cnt, err)
	}
}
