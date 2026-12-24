package service

import (
	"context"
	"path/filepath"
	"testing"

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
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/inventory/repo"
)

// fakeTowerWallet 模拟 wallet 扣款：按币种维护余额并按 biz_id 幂等去重。
type fakeTowerWallet struct {
	walletv1.WalletClient
	balances map[string]int64
	seen     map[string]bool
	calls    int
}

func (w *fakeTowerWallet) Debit(_ context.Context, req *walletv1.DebitRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	w.calls++
	key := req.GetBizType() + "|" + req.GetBizId() + "|" + req.GetCurrency()
	cur := req.GetCurrency()
	if cur == "" {
		cur = "gold"
	}
	if w.seen[key] {
		return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balances[cur], Currency: cur, Duplicate: true}, nil
	}
	if w.balances[cur] < req.GetAmount() {
		return nil, status.Error(codes.FailedPrecondition, "insufficient balance")
	}
	w.seen[key] = true
	w.balances[cur] -= req.GetAmount()
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balances[cur], Currency: cur}, nil
}

// fakeRewardPlayer 模拟 player.AddReward 的 biz_id 幂等发奖。
type fakeRewardPlayer struct {
	playerv1.PlayerClient
	gold    int64
	diamond int64
	seen    map[string]bool
	calls   int
}

func (p *fakeRewardPlayer) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	p.calls++
	if !p.seen[req.GetBizId()] {
		p.seen[req.GetBizId()] = true
		p.gold += req.GetGold()
		p.diamond += req.GetDiamond()
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId(), Gold: p.gold, Diamond: p.diamond}, nil
}

// fakeInventoryConfig 提供防御塔升级与道具效果配置。
type fakeInventoryConfig struct {
	configv1.ConfigClient
	towers []*configv1.TowerLevelConfigInfo
	items  map[int32]*configv1.ItemConfigInfo
}

func (c *fakeInventoryConfig) GetTowerLevels(_ context.Context, _ *configv1.GetTowerLevelsRequest, _ ...grpc.CallOption) (*configv1.GetTowerLevelsReply, error) {
	return &configv1.GetTowerLevelsReply{Towers: c.towers}, nil
}

func (c *fakeInventoryConfig) GetItemConfig(_ context.Context, req *configv1.GetItemConfigRequest, _ ...grpc.CallOption) (*configv1.ItemConfigInfo, error) {
	it, ok := c.items[req.GetItemId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "item not found")
	}
	return it, nil
}

type inventoryFixture struct {
	r      *repo.Repository
	svc    *Service
	wallet *fakeTowerWallet
	player *fakeRewardPlayer
}

// newInventoryFixture 用 SQLite 与假下游组装 inventory 服务。
func newInventoryFixture(t *testing.T, cfg *fakeInventoryConfig) *inventoryFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "inv.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	w := &fakeTowerWallet{balances: map[string]int64{}, seen: map[string]bool{}}
	p := &fakeRewardPlayer{seen: map[string]bool{}}
	svc := New(r, nil, w, cfg, p, zap.NewNop())
	return &inventoryFixture{r: r, svc: svc, wallet: w, player: p}
}

// TestUpgradeTower 验证塔解锁/升级费用、重复 biz_id 幂等、满级拒绝与余额不足不升级。
func TestUpgradeTower(t *testing.T) {
	cfg := &fakeInventoryConfig{towers: []*configv1.TowerLevelConfigInfo{
		{
			TowerId: 1, MaxLevel: 3,
			UnlockCost: 0, UnlockCurrency: "gold",
			UpgradeCostBase: 100, UpgradeCostStep: 50, UpgradeCurrency: "gold",
		},
	}}
	f := newInventoryFixture(t, cfg)
	f.wallet.balances["gold"] = 250
	ctx := context.Background()

	// 首次解锁不扣费
	rep, err := f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 1, TowerId: 1, BizId: "b1"})
	if err != nil || !rep.GetOk() || rep.GetLevel() != 1 || rep.GetCost() != 0 || rep.GetDuplicate() {
		t.Fatalf("unlock tower: rep=%+v err=%v", rep, err)
	}
	// 1→2 级扣 100 金币
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 1, TowerId: 1, BizId: "b2"})
	if err != nil || !rep.GetOk() || rep.GetLevel() != 2 || rep.GetCost() != 100 {
		t.Fatalf("upgrade to l2: rep=%+v err=%v", rep, err)
	}
	if f.wallet.balances["gold"] != 150 {
		t.Fatalf("balance after l2 = %d, want 150", f.wallet.balances["gold"])
	}
	// 同一 biz_id 幂等返回首次结果且不重复扣费
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 1, TowerId: 1, BizId: "b2"})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() || rep.GetLevel() != 2 || rep.GetCost() != 100 {
		t.Fatalf("duplicate upgrade: rep=%+v err=%v", rep, err)
	}
	if f.wallet.balances["gold"] != 150 {
		t.Fatalf("duplicate upgrade charged again: balance=%d", f.wallet.balances["gold"])
	}
	// 2→3 级费用 = base + step*(fromLevel-1) = 150
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 1, TowerId: 1, BizId: "b3"})
	if err != nil || !rep.GetOk() || rep.GetLevel() != 3 || rep.GetCost() != 150 || f.wallet.balances["gold"] != 0 {
		t.Fatalf("upgrade to l3: rep=%+v balance=%d err=%v", rep, f.wallet.balances["gold"], err)
	}
	// 达到最大等级后拒绝
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 1, TowerId: 1, BizId: "b4"})
	if err != nil || rep.GetOk() || rep.GetReason() != "max level reached" {
		t.Fatalf("upgrade at max level: rep=%+v err=%v", rep, err)
	}

	// 余额不足：升级被业务拒绝，等级与余额保持不变
	f.wallet.balances["gold"] = 50
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 2, TowerId: 1, BizId: "p2-b1"})
	if err != nil || !rep.GetOk() || rep.GetLevel() != 1 {
		t.Fatalf("unlock player 2: rep=%+v err=%v", rep, err)
	}
	rep, err = f.svc.UpgradeTower(ctx, &inventoryv1.UpgradeTowerRequest{PlayerId: 2, TowerId: 1, BizId: "p2-b2"})
	if err != nil || rep.GetOk() || rep.GetReason() != "insufficient gold balance" || rep.GetLevel() != 1 {
		t.Fatalf("insufficient upgrade: rep=%+v err=%v", rep, err)
	}
	if f.wallet.balances["gold"] != 50 {
		t.Fatalf("insufficient upgrade changed balance: %d", f.wallet.balances["gold"])
	}
}

// TestUseItem 验证道具消耗与效果发放、同一 biz_id 幂等不重复扣减/发奖以及数量不足拒绝。
func TestUseItem(t *testing.T) {
	cfg := &fakeInventoryConfig{items: map[int32]*configv1.ItemConfigInfo{
		1: {ItemId: 1, Enabled: true, EffectJson: `{"gold":100,"diamond":2,"items":[{"item_id":2,"count":1}]}`},
		3: {ItemId: 3, Enabled: false, EffectJson: `{"gold":10}`},
	}}
	f := newInventoryFixture(t, cfg)
	ctx := context.Background()
	if _, _, err := f.r.AddItem(ctx, 1, 1, 2, "seed-item1"); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	rep, err := f.svc.UseItem(ctx, &inventoryv1.UseItemRequest{PlayerId: 1, ItemId: 1, Count: 1, BizId: "use-1"})
	if err != nil || !rep.GetOk() || rep.GetDuplicate() || rep.GetRemaining() != 1 || rep.GetGold() != 100 || rep.GetDiamond() != 2 {
		t.Fatalf("use item: rep=%+v err=%v", rep, err)
	}
	var effectItem int64
	effectItem, _ = f.r.GetItemCount(ctx, 1, 2)
	if f.player.gold != 100 || f.player.diamond != 2 || effectItem != 1 {
		t.Fatalf("effects not granted: gold=%d diamond=%d item2=%d", f.player.gold, f.player.diamond, effectItem)
	}

	// 重复 biz_id 幂等：不重复消耗、不重复发奖
	rep, err = f.svc.UseItem(ctx, &inventoryv1.UseItemRequest{PlayerId: 1, ItemId: 1, Count: 1, BizId: "use-1"})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() || rep.GetRemaining() != 1 {
		t.Fatalf("duplicate use: rep=%+v err=%v", rep, err)
	}
	effectItem, _ = f.r.GetItemCount(ctx, 1, 2)
	if f.player.gold != 100 || f.player.diamond != 2 || effectItem != 1 {
		t.Fatalf("duplicate use granted again: gold=%d diamond=%d item2=%d", f.player.gold, f.player.diamond, effectItem)
	}

	// 数量不足：business reject，不扣减不写流水
	rep, err = f.svc.UseItem(ctx, &inventoryv1.UseItemRequest{PlayerId: 1, ItemId: 1, Count: 2, BizId: "use-2"})
	if err != nil || rep.GetOk() || rep.GetReason() != "insufficient item count" || rep.GetRemaining() != 1 {
		t.Fatalf("insufficient use: rep=%+v err=%v", rep, err)
	}
	// 禁用道具与不存在的道具配置
	rep, err = f.svc.UseItem(ctx, &inventoryv1.UseItemRequest{PlayerId: 1, ItemId: 3, Count: 1, BizId: "use-3"})
	if err != nil || rep.GetOk() || rep.GetReason() != "item disabled" {
		t.Fatalf("disabled item use: rep=%+v err=%v", rep, err)
	}
	rep, err = f.svc.UseItem(ctx, &inventoryv1.UseItemRequest{PlayerId: 1, ItemId: 99, Count: 1, BizId: "use-4"})
	if err != nil || rep.GetOk() || rep.GetReason() != "item config not found" {
		t.Fatalf("unknown item use: rep=%+v err=%v", rep, err)
	}
}
