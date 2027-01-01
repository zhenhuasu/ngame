package reward

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
)

// granterFakeWallet 按 (biz_type,biz_id,currency) 幂等记录 wallet 入账。
type granterFakeWallet struct {
	walletv1.WalletClient
	mu       sync.Mutex
	seen     map[string]bool
	requests []*walletv1.CreditRequest
	fail     bool
	block    bool
}

func (f *granterFakeWallet) Credit(ctx context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.fail {
		return nil, errors.New("wallet down")
	}
	key := req.GetBizType() + "|" + req.GetBizId() + "|" + req.GetCurrency()
	if !f.seen[key] {
		f.seen[key] = true
	}
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Duplicate: false}, nil
}

// granterFakePlayer 按 biz_id 幂等记录 player.AddReward 调用。
type granterFakePlayer struct {
	playerv1.PlayerClient
	mu       sync.Mutex
	seen     map[string]bool
	requests []*playerv1.AddRewardRequest
	fail     bool
}

func (f *granterFakePlayer) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.fail {
		return nil, errors.New("player down")
	}
	if !f.seen[req.GetBizId()] {
		f.seen[req.GetBizId()] = true
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// granterFakeInventory 按 biz_id 幂等记录道具发放。
type granterFakeInventory struct {
	inventoryv1.InventoryClient
	mu       sync.Mutex
	seen     map[string]bool
	requests []*inventoryv1.AddItemRequest
	fail     bool
}

func (f *granterFakeInventory) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.fail {
		return nil, errors.New("inventory down")
	}
	if !f.seen[req.GetBizId()] {
		f.seen[req.GetBizId()] = true
	}
	return &inventoryv1.AddItemReply{Ok: true}, nil
}

// TestGranterWalletCurrencyAndIdempotency 验证 wallet 币种 biz_id 规则、经验/道具后缀、重复调用幂等。
func TestGranterWalletCurrencyAndIdempotency(t *testing.T) {
	w := &granterFakeWallet{seen: map[string]bool{}}
	p := &granterFakePlayer{seen: map[string]bool{}}
	inv := &granterFakeInventory{seen: map[string]bool{}}
	g := NewGranter(Clients{Wallet: w, Player: p, Inventory: inv})
	rw := &Reward{
		Gold: 100, Diamond: 5, Exp: 20,
		Items: []Item{{ItemID: 7, Count: 2}},
	}
	spec := GrantSpec{
		BizType:                 "arena_season_reward",
		BizID:                   "arena_season:1:42",
		WalletBizIDWithCurrency: true,
		ExpBizIDSuffix:          ":exp",
		Timeout:                 time.Second,
	}
	for i := 0; i < 2; i++ {
		if err := g.Grant(context.Background(), 42, rw, spec); err != nil {
			t.Fatalf("grant attempt %d: %v", i, err)
		}
	}
	if len(w.requests) != 4 { // 两次调用各发起 gold/diamond，幂等由下游按 key 去重
		t.Fatalf("wallet requests want 4 got %d", len(w.requests))
	}
	if w.requests[0].GetBizId() != "arena_season:1:42:gold" || w.requests[0].GetBizType() != "arena_season_reward" ||
		w.requests[1].GetBizId() != "arena_season:1:42:diamond" {
		t.Fatalf("wallet request biz_id/biz_type unexpected: %+v %+v", w.requests[0], w.requests[1])
	}
	if len(p.requests) != 2 || p.requests[0].GetBizId() != "arena_season:1:42:exp" || p.requests[0].GetExp() != 20 {
		t.Fatalf("player exp request unexpected: %+v", p.requests)
	}
	if len(inv.requests) != 2 || inv.requests[0].GetBizId() != "arena_season:1:42:item:7" || inv.requests[0].GetCount() != 2 {
		t.Fatalf("inventory request unexpected: %+v", inv.requests)
	}
}

// TestGranterPartialFailureAndRetry 验证任一步失败返回带步骤上下文的错误，
// 清理故障后重试只补齐剩余步骤（已成功步骤由 biz_id 幂等命中，不重复入账）。
func TestGranterPartialFailureAndRetry(t *testing.T) {
	w := &granterFakeWallet{seen: map[string]bool{}}
	p := &granterFakePlayer{seen: map[string]bool{}}
	inv := &granterFakeInventory{seen: map[string]bool{}, fail: true}
	g := NewGranter(Clients{Wallet: w, Player: p, Inventory: inv})
	rw := &Reward{Gold: 10, Exp: 5, Items: []Item{{ItemID: 3, Count: 1}}}
	spec := GrantSpec{BizType: "admin_grant", BizID: "biz-1", ExpBizIDSuffix: ""}
	if err := g.Grant(context.Background(), 7, rw, spec); err == nil || !strings.Contains(err.Error(), "grant item 3: ") {
		t.Fatalf("inventory failure should include step prefix, got %v", err)
	}
	if len(w.requests) != 1 || len(p.requests) != 1 || len(inv.requests) != 1 {
		t.Fatalf("expected partial calls before failure: w=%d p=%d inv=%d", len(w.requests), len(p.requests), len(inv.requests))
	}
	if p.requests[0].GetBizId() != "biz-1" {
		t.Fatalf("admin exp biz_id should not append suffix, got %q", p.requests[0].GetBizId())
	}
	inv.fail = false
	if err := g.Grant(context.Background(), 7, rw, spec); err != nil {
		t.Fatalf("retry after recovery: %v", err)
	}
	if len(inv.requests) != 2 || inv.requests[1].GetBizId() != "biz-1:item:3" {
		t.Fatalf("retry should reuse same biz_id: %+v", inv.requests)
	}
}

// TestGranterRankPlayerFallback 验证 wallet 缺失时金币/钻石回退 player，并追加 :gold/:diamond 后缀。
func TestGranterRankPlayerFallback(t *testing.T) {
	p := &granterFakePlayer{seen: map[string]bool{}}
	g := NewGranter(Clients{Player: p})
	rw := &Reward{Gold: 100, Diamond: 10}
	spec := GrantSpec{BizType: "rank_season_reward", BizID: "rank_season:1:42", AllowPlayerFallback: true, Timeout: time.Second}
	if err := g.Grant(context.Background(), 42, rw, spec); err != nil {
		t.Fatalf("fallback grant: %v", err)
	}
	if len(p.requests) != 2 || p.requests[0].GetBizId() != "rank_season:1:42:gold" || p.requests[0].GetGold() != 100 ||
		p.requests[1].GetBizId() != "rank_season:1:42:diamond" || p.requests[1].GetDiamond() != 10 {
		t.Fatalf("fallback requests unexpected: %+v", p.requests)
	}
	// 未允许回退且无 wallet 时必须显式报客户端缺失，避免静默漏发。
	g2 := NewGranter(Clients{Player: p})
	err := g2.Grant(context.Background(), 42, rw, GrantSpec{BizType: "arena_season_reward", BizID: "b"})
	if err == nil || err.Error() != "wallet client unavailable" {
		t.Fatalf("missing wallet should fail, got %v", err)
	}
}

// TestGranterTimeout 验证下游阻塞时按 GrantSpec.Timeout 有界返回，不会无限占用发奖协程。
func TestGranterTimeout(t *testing.T) {
	w := &granterFakeWallet{seen: map[string]bool{}, block: true}
	g := NewGranter(Clients{Wallet: w})
	start := time.Now()
	err := g.Grant(context.Background(), 1, &Reward{Gold: 1}, GrantSpec{
		BizType: "rank_season_reward", BizID: "b", Timeout: 20 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "credit gold") {
		t.Fatalf("timeout should return credit gold error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timeout not enforced, elapsed=%v", elapsed)
	}
}
