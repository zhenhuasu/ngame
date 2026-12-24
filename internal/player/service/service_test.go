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
	"ngame/internal/player/model"
	"ngame/internal/player/repo"
	"ngame/pkg/config"
)

// idempotentWallet 模拟 wallet 的 (biz_type,biz_id,currency) 幂等入账，便于验证重复领奖不重复发钱。
type idempotentWallet struct {
	walletv1.WalletClient
	balances map[string]int64
	seen     map[string]bool
	calls    int
}

func (w *idempotentWallet) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	w.calls++
	key := req.GetBizType() + "|" + req.GetBizId() + "|" + req.GetCurrency()
	if w.seen[key] {
		return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balances[req.GetCurrency()], Currency: req.GetCurrency(), Duplicate: true}, nil
	}
	w.seen[key] = true
	w.balances[req.GetCurrency()] += req.GetAmount()
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: w.balances[req.GetCurrency()], Currency: req.GetCurrency()}, nil
}

// idempotentInventory 模拟 inventory.AddItem 的 biz_id 幂等。
type idempotentInventory struct {
	inventoryv1.InventoryClient
	counts map[int32]int64
	seen   map[string]bool
	calls  int
}

func (i *idempotentInventory) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	i.calls++
	key := req.GetBizId()
	if i.seen[key] {
		return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
	}
	i.seen[key] = true
	i.counts[req.GetItemId()] += req.GetCount()
	return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
}

// fakeStageConfig 返回预设关卡元数据。
type fakeStageConfig struct {
	configv1.ConfigClient
	stages map[int32]*configv1.StageInfo
}

func (f *fakeStageConfig) GetStageMeta(_ context.Context, req *configv1.GetStageMetaRequest, _ ...grpc.CallOption) (*configv1.StageInfo, error) {
	st, ok := f.stages[req.GetStageId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "stage not found")
	}
	return st, nil
}

// TestCheckStageUnlock 验证前置关卡与星级条件的解锁判断。
func TestCheckStageUnlock(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "player.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cfg := &fakeStageConfig{stages: map[int32]*configv1.StageInfo{
		1: {StageId: 1, Enabled: true},
		2: {StageId: 2, Enabled: true, UnlockPrevStageId: 1, UnlockPrevStars: 1},
		3: {StageId: 3, Enabled: true, UnlockPrevStageId: 2, UnlockPrevStars: 2},
	}}
	svc := New(r, nil, nil, cfg, nil, config.CacheConfig{}, zap.NewNop())
	ctx := context.Background()

	rep, err := svc.CheckStageUnlock(ctx, &playerv1.CheckStageUnlockRequest{PlayerId: 1, StageId: 1})
	if err != nil || !rep.GetUnlocked() {
		t.Fatalf("stage 1 should be unlocked: rep=%+v err=%v", rep, err)
	}
	rep, err = svc.CheckStageUnlock(ctx, &playerv1.CheckStageUnlockRequest{PlayerId: 1, StageId: 2})
	if err != nil || rep.GetUnlocked() {
		t.Fatalf("stage 2 should be locked without progress: rep=%+v err=%v", rep, err)
	}
	if err := r.CreateProgress(ctx, &model.StageProgress{PlayerID: 1, StageID: 1, Stars: 3}); err != nil {
		t.Fatal(err)
	}
	rep, err = svc.CheckStageUnlock(ctx, &playerv1.CheckStageUnlockRequest{PlayerId: 1, StageId: 2})
	if err != nil || !rep.GetUnlocked() || rep.GetPrevStars() != 3 {
		t.Fatalf("stage 2 should unlock after stage 1 stars: rep=%+v err=%v", rep, err)
	}
	rep, err = svc.CheckStageUnlock(ctx, &playerv1.CheckStageUnlockRequest{PlayerId: 1, StageId: 3})
	if err != nil || rep.GetUnlocked() {
		t.Fatalf("stage 3 should be locked without stage 2 progress: rep=%+v err=%v", rep, err)
	}
}

// TestClaimStageReward 验证首通/星级奖励的条件校验、幂等发放与重复领取不重复入账。
func TestClaimStageReward(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "player.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := r.CreatePlayer(context.Background(), &model.Player{ID: 1}); err != nil {
		t.Fatalf("create player: %v", err)
	}
	cfg := &fakeStageConfig{stages: map[int32]*configv1.StageInfo{
		1: {
			StageId: 1, Enabled: true,
			FirstClearRewardJson: `{"gold":200,"diamond":10,"exp":50,"items":[{"item_id":1,"count":1}]}`,
			StarRewardsJson:      `{"stars_3":{"gold":100,"diamond":5}}`,
		},
	}}
	w := &idempotentWallet{balances: map[string]int64{}, seen: map[string]bool{}}
	inv := &idempotentInventory{counts: map[int32]int64{}, seen: map[string]bool{}}
	svc := New(r, nil, w, cfg, inv, config.CacheConfig{}, zap.NewNop())
	ctx := context.Background()

	// 未通关时领取首通奖励应被拒绝
	rep, err := svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 1, StageId: 1, ClaimType: "first_clear"})
	if err != nil || rep.GetOk() || rep.GetReason() != "stage not cleared" {
		t.Fatalf("claim before clear: rep=%+v err=%v", rep, err)
	}

	if err := r.CreateProgress(ctx, &model.StageProgress{PlayerID: 1, StageID: 1, Stars: 3}); err != nil {
		t.Fatal(err)
	}
	rep, err = svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 1, StageId: 1, ClaimType: "first_clear"})
	if err != nil || !rep.GetOk() || rep.GetDuplicate() || rep.GetGold() != 200 || rep.GetDiamond() != 10 {
		t.Fatalf("claim first_clear: rep=%+v err=%v", rep, err)
	}
	if w.balances["gold"] != 200 || w.balances["diamond"] != 10 || inv.counts[1] != 1 {
		t.Fatalf("first_clear rewards not granted: gold=%d diamond=%d items=%v",
			w.balances["gold"], w.balances["diamond"], inv.counts)
	}

	// 重复领取：返回 duplicate=true 且下游幂等键一致，不重复发钱/道具
	rep, err = svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 1, StageId: 1, ClaimType: "first_clear"})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() {
		t.Fatalf("claim first_clear duplicate: rep=%+v err=%v", rep, err)
	}
	if w.balances["gold"] != 200 || w.balances["diamond"] != 10 || inv.counts[1] != 1 {
		t.Fatalf("duplicate claim granted rewards again: gold=%d diamond=%d items=%v",
			w.balances["gold"], w.balances["diamond"], inv.counts)
	}

	// 星级宝箱
	rep, err = svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 1, StageId: 1, ClaimType: "stars_3"})
	if err != nil || !rep.GetOk() || rep.GetDuplicate() || rep.GetGold() != 100 || rep.GetDiamond() != 5 {
		t.Fatalf("claim stars_3: rep=%+v err=%v", rep, err)
	}
	if w.balances["gold"] != 300 || w.balances["diamond"] != 15 {
		t.Fatalf("stars_3 rewards mismatch: gold=%d diamond=%d", w.balances["gold"], w.balances["diamond"])
	}
	rep, err = svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 1, StageId: 1, ClaimType: "stars_3"})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() || w.balances["gold"] != 300 {
		t.Fatalf("stars_3 duplicate: rep=%+v gold=%d err=%v", rep, w.balances["gold"], err)
	}

	// 星级不足
	if err := r.CreateProgress(ctx, &model.StageProgress{PlayerID: 2, StageID: 1, Stars: 2}); err != nil {
		t.Fatal(err)
	}
	rep, err = svc.ClaimStageReward(ctx, &playerv1.ClaimStageRewardRequest{PlayerId: 2, StageId: 1, ClaimType: "stars_3"})
	if err != nil || rep.GetOk() || rep.GetReason() != "stars not enough" {
		t.Fatalf("stars_3 with 2 stars: rep=%+v err=%v", rep, err)
	}
}
