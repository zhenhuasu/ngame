package repo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ngame/internal/shop/model"
)

// newTestRepo 创建独立的 SQLite 测试库并完成迁移。
func newTestRepo(t *testing.T) (*Repository, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "shop.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return r, db
}

// TestReserveOrderAndLimit 验证同一事务内占用限购、超限回滚以及同 biz_id 幂等复用已有订单。
func TestReserveOrderAndLimit(t *testing.T) {
	r, _ := newTestRepo(t)
	ctx := context.Background()
	now := time.Now()
	newOrder := func(id, biz string) *model.Order {
		return &model.Order{
			ID: id, PlayerID: 1, BizID: biz, ProductID: "p1",
			Currency: "gold", Price: 100, RewardJSON: `{"gold":0}`,
			Status: model.StatusCreated, LimitPeriod: "2026-12-23",
			CreatedAt: now, UpdatedAt: now,
		}
	}

	created, existing, err := r.ReserveAndCreateOrder(ctx, newOrder("o1", "b1"), true, 2)
	if err != nil || !created || existing != nil {
		t.Fatalf("reserve first: created=%v existing=%+v err=%v", created, existing, err)
	}
	// 相同 biz_id 重放复用已有订单，不重复占额度
	created, existing, err = r.ReserveAndCreateOrder(ctx, newOrder("o1b", "b1"), true, 2)
	if err != nil || created || existing == nil || existing.ID != "o1" {
		t.Fatalf("duplicate biz: created=%v existing=%+v err=%v", created, existing, err)
	}
	if created, _, err := r.ReserveAndCreateOrder(ctx, newOrder("o2", "b2"), true, 2); err != nil || !created {
		t.Fatalf("reserve second: created=%v err=%v", created, err)
	}
	// 第三次超过限购 2 次：事务回滚，订单与计数均不变
	if _, _, err := r.ReserveAndCreateOrder(ctx, newOrder("o3", "b3"), true, 2); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expect limit exceeded, got %v", err)
	}
	if o, err := r.GetOrderByBiz(ctx, 1, "b3"); err != nil || o != nil {
		t.Fatalf("limit-exceeded order should be rolled back: o=%+v err=%v", o, err)
	}
	rows, err := r.ListUsedLimits(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].Used != 2 {
		t.Fatalf("limit rows = %+v err=%v", rows, err)
	}
	lim := rows[0]
	// 归还包括下限保护
	if err := r.ReleaseLimit(ctx, 1, lim.ProductID, lim.PeriodKey); err != nil {
		t.Fatalf("release: %v", err)
	}
	rows, _ = r.ListUsedLimits(ctx, 1)
	if rows[0].Used != 1 {
		t.Fatalf("used after release = %d, want 1", rows[0].Used)
	}
}

// TestOrderStateTransitions 验证状态机条件更新、重试计数与超时订单扫描条件。
func TestOrderStateTransitions(t *testing.T) {
	r, db := newTestRepo(t)
	ctx := context.Background()
	now := time.Now()
	o := &model.Order{
		ID: "o1", PlayerID: 1, BizID: "b1", ProductID: "p1",
		Currency: "gold", Price: 10, RewardJSON: "{}",
		Status: model.StatusCreated, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := r.ReserveAndCreateOrder(ctx, o, false, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	if ok, err := r.MarkDelivered(ctx, 1, "o1"); err != nil || ok {
		t.Fatalf("delivered from created must fail: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkCharged(ctx, 1, "o1"); err != nil || ok {
		t.Fatalf("charge from created must fail: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkCharging(ctx, 1, "o1"); err != nil || !ok {
		t.Fatalf("mark charging: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkCharging(ctx, 1, "o1"); err != nil || ok {
		t.Fatalf("second charging must not transition: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkCharged(ctx, 1, "o1"); err != nil || !ok {
		t.Fatalf("charge: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkCharged(ctx, 1, "o1"); err != nil || ok {
		t.Fatalf("second charge must not transition: ok=%v err=%v", ok, err)
	}
	if n, err := r.IncRetry(ctx, 1, "o1", "boom"); err != nil || n != 1 {
		t.Fatalf("inc retry: n=%d err=%v", n, err)
	}
	if ok, err := r.MarkDelivered(ctx, 1, "o1"); err != nil || !ok {
		t.Fatalf("deliver: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkFailed(ctx, 1, "o1", "late"); err != nil || ok {
		t.Fatalf("delivered order must not become failed: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkClosed(ctx, 1, "o1", "late"); err != nil || ok {
		t.Fatalf("delivered order must not be closed: ok=%v err=%v", ok, err)
	}

	// 构造一条更新时间很早的 created 订单，验证扫描按状态与时间过滤
	stale := &model.Order{
		ID: "o2", PlayerID: 2, BizID: "b2", ProductID: "p1",
		Currency: "gold", Price: 10, RewardJSON: "{}", Status: model.StatusCreated,
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}
	if _, _, err := r.ReserveAndCreateOrder(ctx, stale, false, 0); err != nil {
		t.Fatalf("create stale: %v", err)
	}
	fresh := &model.Order{
		ID: "o3", PlayerID: 2, BizID: "b3", ProductID: "p1",
		Currency: "gold", Price: 10, RewardJSON: "{}", Status: model.StatusCreated,
		CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := r.ReserveAndCreateOrder(ctx, fresh, false, 0); err != nil {
		t.Fatalf("create fresh: %v", err)
	}
	rows, err := r.ListStaleOrders(ctx, model.StatusCreated, now.Add(-time.Minute), 10)
	if err != nil || len(rows) != 1 || rows[0].ID != "o2" {
		t.Fatalf("stale orders = %+v err=%v", rows, err)
	}
	// MarkClosed 仅对 created 生效，并更新 updated_at
	if ok, err := r.MarkClosed(ctx, 2, "o2", "timeout"); err != nil || !ok {
		t.Fatalf("close stale: ok=%v err=%v", ok, err)
	}
	var closed model.Order
	if err := db.Where("id = ?", "o2").First(&closed).Error; err != nil || closed.Status != model.StatusClosed {
		t.Fatalf("closed order = %+v err=%v", closed, err)
	}
}
