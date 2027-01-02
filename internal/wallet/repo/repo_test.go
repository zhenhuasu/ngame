package repo

import (
	"context"
	"errors"
	"testing"

	"gorm.io/gorm"

	"ngame/internal/testkit"
)

// memDB 为每个测试创建独立的 SQLite 文件库并迁移账本表，统一复用 testkit 的清理逻辑。
func memDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testkit.OpenSQLite(t, "wallet.db")
	if err := New(db).AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestNormalizeCurrency 验证空字符串兼容旧客户端默认金币，钻石独立，未知币种显式报错。
func TestNormalizeCurrency(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  error
	}{
		{"", CurrencyGold, nil},
		{"gold", CurrencyGold, nil},
		{"diamond", CurrencyDiamond, nil},
		{"silver", "", ErrUnsupportedCurrency},
	}
	for _, tc := range cases {
		got, err := NormalizeCurrency(tc.in)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Fatalf("NormalizeCurrency(%q) = (%q, %v), want (%q, %v)", tc.in, got, err, tc.want, tc.err)
		}
	}
}

// TestMultiCurrencyLedger 验证金币与钻石分账本记账、幂等重放、余额不足回滚。
func TestMultiCurrencyLedger(t *testing.T) {
	db := memDB(t)
	r := New(db)
	ctx := context.Background()

	// 金币与钻石分别入账，互不影响
	if bal, dup, err := r.Credit(ctx, 1, 100, "test", "g1", ""); err != nil || dup || bal != 100 {
		t.Fatalf("credit gold: bal=%d dup=%v err=%v", bal, dup, err)
	}
	if bal, dup, err := r.Credit(ctx, 1, 40, "test", "d1", "diamond"); err != nil || dup || bal != 40 {
		t.Fatalf("credit diamond: bal=%d dup=%v err=%v", bal, dup, err)
	}
	if got, err := r.GetBalance(ctx, 1, "gold"); err != nil || got != 100 {
		t.Fatalf("gold balance = %d err=%v", got, err)
	}
	if got, err := r.GetBalance(ctx, 1, "diamond"); err != nil || got != 40 {
		t.Fatalf("diamond balance = %d err=%v", got, err)
	}

	// 相同 biz_id 重复入账应幂等，不重复加钱
	if bal, dup, err := r.Credit(ctx, 1, 100, "test", "g1", "gold"); err != nil || !dup || bal != 100 {
		t.Fatalf("duplicate credit gold: bal=%d dup=%v err=%v", bal, dup, err)
	}

	// 扣减与重复扣减
	if bal, dup, err := r.Debit(ctx, 1, 30, "shop", "o1", "diamond"); err != nil || dup || bal != 10 {
		t.Fatalf("debit diamond: bal=%d dup=%v err=%v", bal, dup, err)
	}
	if bal, dup, err := r.Debit(ctx, 1, 30, "shop", "o1", "diamond"); err != nil || !dup || bal != 10 {
		t.Fatalf("duplicate debit diamond: bal=%d dup=%v err=%v", bal, dup, err)
	}

	// 余额不足应回滚流水，同一 biz_id 在充值后可重试成功
	if _, _, err := r.Debit(ctx, 1, 50, "shop", "o2", "diamond"); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("expected insufficient, got %v", err)
	}
	var cnt int64
	if err := db.Table("diamond_ledger").Where("biz_id = ?", "o2").Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("insufficient debit should not write ledger: cnt=%d err=%v", cnt, err)
	}
	if _, _, err := r.Credit(ctx, 1, 40, "topup", "d2", "diamond"); err != nil {
		t.Fatalf("credit diamond again: %v", err)
	}
	if bal, dup, err := r.Debit(ctx, 1, 50, "shop", "o2", "diamond"); err != nil || dup || bal != 0 {
		t.Fatalf("retry debit diamond after topup: bal=%d dup=%v err=%v", bal, dup, err)
	}

	// 两种账本分离：金币流水不落到钻石表
	if err := db.Table("diamond_ledger").Where("biz_id = ?", "g1").Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("gold ledger leaked into diamond table: cnt=%d err=%v", cnt, err)
	}
}

// TestGetBalanceReadsPrimaryUnderReplicationLag 验证 DATA-2：主从延迟时余额查询仍走主库。
//
// 主库余额为 100，从库预置旧值 50；普通 dbresolver 读命中从库（证明分流生效），
// 而仓储 GetBalance 通过 mysql.Primary 强制读主库返回最新 100。
func TestGetBalanceReadsPrimaryUnderReplicationLag(t *testing.T) {
	pair := testkit.OpenSQLiteWithReplica(t, "wallet_lag")
	if err := New(pair.Primary).AutoMigrate(); err != nil {
		t.Fatalf("migrate primary: %v", err)
	}
	if err := New(pair.Replica).AutoMigrate(); err != nil {
		t.Fatalf("migrate replica: %v", err)
	}
	ctx := context.Background()
	if bal, _, err := New(pair.Primary).Credit(ctx, 1, 100, "test", "lag-primary", "gold"); err != nil || bal != 100 {
		t.Fatalf("seed primary: bal=%d err=%v", bal, err)
	}
	if bal, _, err := New(pair.Replica).Credit(ctx, 1, 50, "test", "lag-replica", "gold"); err != nil || bal != 50 {
		t.Fatalf("seed replica: bal=%d err=%v", bal, err)
	}

	// 直接普通读应路由到从库，确认 dbresolver 分流确实生效。
	var stale struct {
		Balance int64 `gorm:"column:balance"`
	}
	if err := pair.Resolved.Table("gold_account").Select("balance").
		Where("player_id = ?", 1).Take(&stale).Error; err != nil {
		t.Fatalf("plain resolved read: %v", err)
	}
	if stale.Balance != 50 {
		t.Fatalf("plain read should hit stale replica, got %d", stale.Balance)
	}

	got, err := New(pair.Resolved).GetBalance(ctx, 1, "gold")
	if err != nil {
		t.Fatalf("get balance: %v", err)
	}
	if got != 100 {
		t.Fatalf("sensitive balance read returned stale %d, want primary 100", got)
	}
}
