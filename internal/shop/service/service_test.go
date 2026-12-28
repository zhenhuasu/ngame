package service

import (
	"context"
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

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/shop/model"
	"ngame/internal/shop/repo"
	"ngame/pkg/config"
	"ngame/pkg/idgen"
)

// fakeWalletClient 模拟 wallet 强一致账本，按币种扣款并在余额不足时返回 FailedPrecondition。
type fakeWalletClient struct {
	walletv1.WalletClient
	balance   map[int64]int64
	calls     int
	refunds   []*walletv1.RefundRequest
	refundErr error
}

func (f *fakeWalletClient) Refund(_ context.Context, req *walletv1.RefundRequest, _ ...grpc.CallOption) (*walletv1.RefundReply, error) {
	f.refunds = append(f.refunds, req)
	if f.refundErr != nil {
		return nil, f.refundErr
	}
	bal := f.balance[req.GetPlayerId()]
	if req.GetOriginalBizType() == "shop_purchase" {
		bal += req.GetAmount()
	} else {
		if bal < req.GetAmount() {
			return nil, status.Error(codes.FailedPrecondition, "insufficient balance")
		}
		bal -= req.GetAmount()
	}
	f.balance[req.GetPlayerId()] = bal
	return &walletv1.RefundReply{
		PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Balance: bal, Amount: req.GetAmount(),
	}, nil
}

func (f *fakeWalletClient) Debit(_ context.Context, req *walletv1.DebitRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.calls++
	if f.balance[req.GetPlayerId()] < req.GetAmount() {
		return nil, status.Error(codes.FailedPrecondition, "insufficient balance")
	}
	f.balance[req.GetPlayerId()] -= req.GetAmount()
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: f.balance[req.GetPlayerId()], Currency: req.GetCurrency()}, nil
}

// fakePlayerClient 记录发奖调用，可注入错误模拟下游暂时不可用。
type fakePlayerClient struct {
	playerv1.PlayerClient
	err   error
	calls int
	gold  int64
}

func (f *fakePlayerClient) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	f.gold += req.GetGold()
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId(), Gold: req.GetGold()}, nil
}

// fakeInventoryClient 记录道具发放调用。
type fakeInventoryClient struct {
	inventoryv1.InventoryClient
	err   error
	calls int
	count int64
}

func (f *fakeInventoryClient) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	f.count += req.GetCount()
	return &inventoryv1.AddItemReply{Ok: true, Count: f.count}, nil
}

// fakeConfigClient 返回固定的商品配置列表。
type fakeConfigClient struct {
	configv1.ConfigClient
	products []*configv1.ShopProductInfo
}

func (f *fakeConfigClient) GetShopProducts(_ context.Context, _ *configv1.GetShopProductsRequest, _ ...grpc.CallOption) (*configv1.GetShopProductsReply, error) {
	return &configv1.GetShopProductsReply{Products: f.products}, nil
}

type shopFixture struct {
	db        *gorm.DB
	repo      *repo.Repository
	svc       *Service
	wallet    *fakeWalletClient
	player    *fakePlayerClient
	inventory *fakeInventoryClient
}

// newShopFixture 用 SQLite + 假下游客户端组装可跑完整状态机的服务实例。
func newShopFixture(t *testing.T, products []*configv1.ShopProductInfo) *shopFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "shop.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	w := &fakeWalletClient{balance: map[int64]int64{}}
	p := &fakePlayerClient{}
	inv := &fakeInventoryClient{}
	svc := New(r, nil, w, p, inv, &fakeConfigClient{products: products},
		nil, idgen.NewSnowflake(1), config.ShopConfig{}, zap.NewNop())
	return &shopFixture{db: db, repo: r, svc: svc, wallet: w, player: p, inventory: inv}
}

// TestLimitPeriod 验证限购周期键计算：none 不限购，daily 按日期，weekly 按 ISO 周，
// 跨年日期归属 ISO 年避免把 12 月底与次年 1 月初误合并为同一周。
func TestLimitPeriod(t *testing.T) {
	d := time.Date(2026, 12, 23, 10, 0, 0, 0, time.Local)
	if key, limited := limitPeriod("none", d); limited || key != "" {
		t.Fatalf("none should not be limited: key=%q limited=%v", key, limited)
	}
	if key, limited := limitPeriod("", d); limited || key != "" {
		t.Fatalf("empty type should not be limited: key=%q limited=%v", key, limited)
	}
	if key, limited := limitPeriod("daily", d); !limited || key != "2026-12-23" {
		t.Fatalf("unexpected daily period: key=%q limited=%v", key, limited)
	}
	if key, limited := limitPeriod("weekly", d); !limited || key != "2026-W52" {
		t.Fatalf("unexpected weekly period: key=%q limited=%v", key, limited)
	}
	if key, limited := limitPeriod("permanent", d); !limited || key != "permanent" {
		t.Fatalf("unexpected permanent period: key=%q limited=%v", key, limited)
	}
	if _, limited := limitPeriod("unknown", d); limited {
		t.Fatal("unknown limit type should be treated as unlimited")
	}
}

// TestBuildBuyReply 验证只有 delivered 视为成功，其余状态返回原因与状态供客户端重试/展示。
func TestBuildBuyReply(t *testing.T) {
	delivered := &model.Order{ID: "1", ProductID: "p", Currency: "gold", Price: 100, Status: model.StatusDelivered}
	rep := buildBuyReply(delivered, true)
	if !rep.GetOk() || !rep.GetDuplicate() || rep.GetStatus() != model.StatusDelivered || rep.GetOrderId() != "1" {
		t.Fatalf("unexpected delivered reply: %+v", rep)
	}
	failed := &model.Order{ID: "2", Status: model.StatusFailed, Reason: "insufficient gold balance"}
	rep = buildBuyReply(failed, false)
	if rep.GetOk() || rep.GetReason() != "insufficient gold balance" || rep.GetStatus() != model.StatusFailed {
		t.Fatalf("unexpected failed reply: %+v", rep)
	}
	created := &model.Order{ID: "3", Status: model.StatusCreated}
	rep = buildBuyReply(created, false)
	if rep.GetOk() || rep.GetReason() != model.StatusCreated {
		t.Fatalf("created order should not be treated as success: %+v", rep)
	}
	if empty := buildBuyReply(nil, false); empty.GetOk() || empty.GetReason() == "" {
		t.Fatalf("nil order reply invalid: %+v", empty)
	}
}

// TestInTimeWindow 验证上下架窗口的边界：0 表示不限制，EndAt 为开区间。
func TestInTimeWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	if !inTimeWindow(&configv1.ShopProductInfo{}, now) {
		t.Fatal("zero window should always be active")
	}
	if inTimeWindow(&configv1.ShopProductInfo{StartAt: 1001}, now) {
		t.Fatal("not started product should be inactive")
	}
	if !inTimeWindow(&configv1.ShopProductInfo{StartAt: 1000, EndAt: 1001}, now) {
		t.Fatal("product at start boundary should be active")
	}
	if inTimeWindow(&configv1.ShopProductInfo{EndAt: 1000}, now) {
		t.Fatal("end boundary should be inactive")
	}
}

// TestLimitCacheTTL 验证快速拒绝计数按周期设置 TTL，避免 key 永久残留。
func TestLimitCacheTTL(t *testing.T) {
	if got := limitCacheTTL("2026-12-23"); got != 24*time.Hour {
		t.Fatalf("daily ttl want 24h got %v", got)
	}
	if got := limitCacheTTL("2026-W52"); got != 7*24*time.Hour {
		t.Fatalf("weekly ttl want 7d got %v", got)
	}
	if got := limitCacheTTL("permanent"); got != time.Hour {
		t.Fatalf("permanent ttl want 1h got %v", got)
	}
}

// TestBuyStateMachine 验证购买状态机：幂等重放、限购拒绝、余额不足标记失败并归还限购额度。
func TestBuyStateMachine(t *testing.T) {
	products := []*configv1.ShopProductInfo{
		{
			ProductId: "p_limited", Currency: "gold", Price: 100,
			RewardJson: `{"gold":50,"items":[{"item_id":1,"count":1}]}`,
			LimitType:  "daily", LimitCount: 1, Enabled: true,
		},
	}
	f := newShopFixture(t, products)
	ctx := context.Background()
	f.wallet.balance[1] = 150

	rep, err := f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 1, ProductId: "p_limited", BizId: "b1"})
	if err != nil || !rep.GetOk() || rep.GetStatus() != model.StatusDelivered || rep.GetDuplicate() {
		t.Fatalf("first buy: rep=%+v err=%v", rep, err)
	}
	if f.wallet.balance[1] != 50 || f.player.gold != 50 || f.inventory.count != 1 {
		t.Fatalf("effects not applied: wallet=%d playerGold=%d item=%d",
			f.wallet.balance[1], f.player.gold, f.inventory.count)
	}

	// 同一 biz_id 重放：返回 duplicate，不重复扣款/发奖
	rep, err = f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 1, ProductId: "p_limited", BizId: "b1"})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() {
		t.Fatalf("duplicate buy: rep=%+v err=%v", rep, err)
	}
	if f.wallet.balance[1] != 50 || f.player.gold != 50 || f.inventory.count != 1 {
		t.Fatalf("duplicate buy duplicated effects: wallet=%d playerGold=%d item=%d",
			f.wallet.balance[1], f.player.gold, f.inventory.count)
	}

	// 新 biz_id 超过每日限购
	rep, err = f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 1, ProductId: "p_limited", BizId: "b2"})
	if err != nil || rep.GetOk() || rep.GetReason() != "purchase limit exceeded" {
		t.Fatalf("limit buy: rep=%+v err=%v", rep, err)
	}

	// 余额不足：订单进入 failed 且不占用限购额度，充值后换 biz_id 可成功购买
	rep, err = f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 2, ProductId: "p_limited", BizId: "p2-b1"})
	if err != nil || rep.GetOk() || rep.GetReason() == "" {
		t.Fatalf("insufficient buy: rep=%+v err=%v", rep, err)
	}
	order, err := f.repo.GetOrderByBiz(ctx, 2, "p2-b1")
	if err != nil || order == nil || order.Status != model.StatusFailed {
		t.Fatalf("insufficient order should be failed: %+v err=%v", order, err)
	}
	limits, err := f.repo.ListUsedLimits(ctx, 2)
	if err != nil || len(limits) != 1 || limits[0].Used != 0 {
		t.Fatalf("limit should be released after failed charge: %+v err=%v", limits, err)
	}
	f.wallet.balance[2] = 200
	rep, err = f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 2, ProductId: "p_limited", BizId: "p2-b2"})
	if err != nil || !rep.GetOk() || rep.GetStatus() != model.StatusDelivered {
		t.Fatalf("buy after topup: rep=%+v err=%v", rep, err)
	}
}

// TestCompensateOrders 验证后台补偿：已扣款未发货订单重试发货；超时未扣款且余额不足订单关闭并归还限购。
func TestCompensateOrders(t *testing.T) {
	products := []*configv1.ShopProductInfo{
		{ProductId: "p1", Currency: "gold", Price: 100, RewardJson: `{"gold":10}`, LimitType: "none", Enabled: true},
	}
	f := newShopFixture(t, products)
	ctx := context.Background()
	f.wallet.balance[1] = 100
	f.player.err = status.Error(codes.Unavailable, "player down")

	// 扣款成功但发货失败：Buy 返回 Unavailable，订单停留在 charged
	if _, err := f.svc.Buy(ctx, &shopv1.BuyRequest{PlayerId: 1, ProductId: "p1", BizId: "b1"}); err == nil {
		t.Fatal("expected unavailable when delivery fails")
	}
	order, err := f.repo.GetOrderByBiz(ctx, 1, "b1")
	if err != nil || order == nil || order.Status != model.StatusCharged {
		t.Fatalf("order should be charged after delivery failure: %+v err=%v", order, err)
	}
	if f.wallet.balance[1] != 0 {
		t.Fatalf("wallet should be debited once: balance=%d", f.wallet.balance[1])
	}

	// 下游恢复后，补偿扫描应把超时 charged 订单重试发货为 delivered
	f.player.err = nil
	if err := f.db.Model(&model.Order{}).Where("id = ?", order.ID).
		Update("updated_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("backdate charged order: %v", err)
	}
	f.svc.CompensateOnce(ctx)
	order, err = f.repo.GetOrder(ctx, 1, order.ID)
	if err != nil || order == nil || order.Status != model.StatusDelivered {
		t.Fatalf("charged order should be compensated to delivered: %+v err=%v", order, err)
	}
	if f.player.gold != 10 {
		t.Fatalf("compensation should grant reward once: gold=%d", f.player.gold)
	}

	// 超时未扣款且余额不足的 created 订单：补偿时标记 failed 并归还限购
	now := time.Now()
	stale := &model.Order{
		ID: "stale-1", PlayerID: 2, BizID: "b2", ProductID: "p1",
		Currency: "gold", Price: 100, RewardJSON: `{"gold":10}`,
		Status: model.StatusCreated, LimitPeriod: "2026-12-23",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}
	// 直接通过 repo 插入并占用限购，模拟进程在扣款前崩溃
	tx := f.db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := tx.Create(&model.PurchaseLimit{
		PlayerID: 2, ProductID: "p1", PeriodKey: "2026-12-23", Used: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Create(stale).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	f.svc.CompensateOnce(ctx)
	order, err = f.repo.GetOrder(ctx, 2, "stale-1")
	if err != nil || order == nil || order.Status != model.StatusFailed {
		t.Fatalf("stale insufficient order should be failed: %+v err=%v", order, err)
	}
	limits, err := f.repo.ListUsedLimits(ctx, 2)
	if err != nil || len(limits) != 1 || limits[0].Used != 0 {
		t.Fatalf("limit should be released when stale order fails: %+v err=%v", limits, err)
	}
}
