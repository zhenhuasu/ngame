package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/rank/model"
	"ngame/internal/rank/repo"
	"ngame/internal/rank/store"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
)

// fakeBackend 用内存结构模拟 Redis ZSet 与 Lua 总星级聚合，保证与服务端 GT 语义一致。
type fakeBackend struct {
	mu         sync.Mutex
	scores     map[string]map[int64]int32
	stageStars map[int64]map[int64]map[int32]int32
	boards     map[int64]map[string]bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		scores:     map[string]map[int64]int32{},
		stageStars: map[int64]map[int64]map[int32]int32{},
		boards:     map[int64]map[string]bool{},
	}
}

func (b *fakeBackend) UpsertScore(_ context.Context, key string, playerID int64, score int32) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.scores[key] == nil {
		b.scores[key] = map[int64]int32{}
	}
	// 对齐 ZADD GT：成员不存在时写入，已存在只在更高分时覆盖。
	if old, ok := b.scores[key][playerID]; !ok || score > old {
		b.scores[key][playerID] = score
	}
	return nil
}

func (b *fakeBackend) Top(_ context.Context, key string, limit int) ([]store.Entry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.topLocked(key, limit), nil
}

func (b *fakeBackend) topLocked(key string, limit int) []store.Entry {
	if limit <= 0 {
		limit = 10
	}
	m := b.scores[key]
	list := make([]store.Entry, 0, len(m))
	for pid, score := range m {
		list = append(list, store.Entry{PlayerID: pid, Score: score})
	}
	// 对齐 Redis ZREVRANGE：分数降序，同分按成员字典序逆序稳定排序。
	sort.Slice(list, func(i, j int) bool {
		if list[i].Score != list[j].Score {
			return list[i].Score > list[j].Score
		}
		return list[i].PlayerID > list[j].PlayerID
	})
	if len(list) > limit {
		list = list[:limit]
	}
	for i := range list {
		list[i].Rank = int32(i + 1)
	}
	return list
}

func (b *fakeBackend) Self(_ context.Context, key string, playerID int64) (int32, int32, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.topLocked(key, 1<<30) {
		if e.PlayerID == playerID {
			return e.Rank, e.Score, nil
		}
	}
	return 0, 0, nil
}

func (b *fakeBackend) AddTotalStars(_ context.Context, seasonID, playerID int64, stageID int32, stars, maxTotalStars int32) (int32, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stageStars[seasonID] == nil {
		b.stageStars[seasonID] = map[int64]map[int32]int32{}
	}
	if b.stageStars[seasonID][playerID] == nil {
		b.stageStars[seasonID][playerID] = map[int32]int32{}
	}
	best := b.stageStars[seasonID][playerID]
	old := best[stageID]
	var sum int32
	for _, v := range best {
		sum += v
	}
	if stars > old {
		newSum := sum - old + stars
		// 对齐 Redis Lua：超过总星上限时拒绝写入 Hash，不污染玩家后续正常更新。
		if maxTotalStars > 0 && newSum > maxTotalStars {
			return sum, true, nil
		}
		best[stageID] = stars
		sum = newSum
	}
	return sum, false, nil
}

func (b *fakeBackend) AddBoard(_ context.Context, seasonID int64, board string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.boards[seasonID] == nil {
		b.boards[seasonID] = map[string]bool{}
	}
	b.boards[seasonID][board] = true
	return nil
}

func (b *fakeBackend) Boards(_ context.Context, seasonID int64) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.boards[seasonID]))
	for board := range b.boards[seasonID] {
		out = append(out, board)
	}
	sort.Strings(out)
	return out, nil
}

// fakeWallet 模拟 wallet 账本：按 (biz_type,biz_id,currency) 幂等，并可注入一次失败验证重试。
type fakeWallet struct {
	walletv1.WalletClient
	balances map[string]int64
	seen     map[string]bool
	failOnce bool
}

func (w *fakeWallet) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	if w.failOnce {
		w.failOnce = false
		return nil, errors.New("wallet temporarily unavailable")
	}
	key := req.GetBizType() + "|" + req.GetBizId() + "|" + req.GetCurrency()
	if w.seen[key] {
		return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Duplicate: true}, nil
	}
	w.seen[key] = true
	w.balances[req.GetCurrency()] += req.GetAmount()
	return &walletv1.BalanceReply{
		PlayerId: req.GetPlayerId(),
		Balance:  w.balances[req.GetCurrency()],
		Currency: req.GetCurrency(),
	}, nil
}

// fakePlayer 记录 AddReward 调用（赛季结算中仅经验走 player）。
type fakePlayer struct {
	playerv1.PlayerClient
	expByBiz map[string]int64
}

func (p *fakePlayer) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	if req.GetExp() > 0 && p.expByBiz[req.GetBizId()] == 0 {
		p.expByBiz[req.GetBizId()] = req.GetExp()
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// fakeInventory 按 biz_id 幂等记录道具发放。
type fakeInventory struct {
	inventoryv1.InventoryClient
	counts map[int32]int64
	seen   map[string]bool
}

func (i *fakeInventory) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	if i.seen[req.GetBizId()] {
		return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
	}
	i.seen[req.GetBizId()] = true
	i.counts[req.GetItemId()] += req.GetCount()
	return &inventoryv1.AddItemReply{Ok: true, Count: i.counts[req.GetItemId()]}, nil
}

// fakeBroker 收集风险事件发布，验证异常分数会产出 risk.event 且普通失败战斗不会误报。
type fakeBroker struct {
	mu        sync.Mutex
	published []publishedEvent
}

type publishedEvent struct {
	subject string
	data    []byte
}

func (b *fakeBroker) Publish(_ context.Context, subject, _ string, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, publishedEvent{subject: subject, data: append([]byte(nil), data...)})
	return nil
}

func (b *fakeBroker) Subscribe(context.Context, string, string, func(context.Context, []byte) error) error {
	return nil
}

func (b *fakeBroker) Close() {}

func (b *fakeBroker) count(subject string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, e := range b.published {
		if e.subject == subject {
			n++
		}
	}
	return n
}

type testRankEnv struct {
	svc     *Service
	repo    *repo.Repository
	backend *fakeBackend
	wallet  *fakeWallet
	player  *fakePlayer
	inv     *fakeInventory
	mq      *fakeBroker
	now     *time.Time
}

// newTestRankEnv 构造基于 sqlite 与内存 fake 的 rank 服务，注入可控时钟验证赛季窗口与到期结算。
func newTestRankEnv(t *testing.T, now time.Time) *testRankEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rank.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	backend := newFakeBackend()
	w := &fakeWallet{balances: map[string]int64{}, seen: map[string]bool{}}
	p := &fakePlayer{expByBiz: map[string]int64{}}
	inv := &fakeInventory{counts: map[int32]int64{}, seen: map[string]bool{}}
	mq := &fakeBroker{}
	clock := now
	svc := New(r, backend, nil, idgen.NewSnowflake(8), p, inv, w, mq, config.RankConfig{
		SettlementIntervalSeconds: 1,
		SettlementLockTTLSeconds:  30,
		ConfigRefreshSeconds:      5,
		MaxStarsPerStage:          3,
		MaxStageScore:             3_000_000,
		MaxTotalStars:             1_000_000,
	}, zap.NewNop())
	svc.now = func() time.Time { return clock }
	return &testRankEnv{
		svc: svc, repo: r, backend: backend, wallet: w, player: p, inv: inv, mq: mq, now: &clock,
	}
}

const testRewardRules = `[{"rank_from":1,"rank_to":1,"reward":{"gold":100,"diamond":10,"exp":5,"items":[{"item_id":1,"count":2}]}},{"rank_from":2,"rank_to":2,"reward":{"gold":50}}]`

// TestHandleSettledSeasonBoardsAndFilters 验证：
//   - 非 verified 与败局事件跳过且不误报风控；
//   - 星级/分数超上限被拒并发布 rank_score_anomaly 风控事件；
//   - 赛季关卡榜、总星级榜（最佳星级累计）、挑战模式榜写入；
//   - 自身排名与 GetTop 无 season 参数兼容查询。
func TestHandleSettledSeasonBoardsAndFilters(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	ctx := context.Background()

	created, err := env.svc.CreateSeason(ctx, &rankv1.CreateSeasonRequest{
		Name:            "S1 测试赛季",
		StartAt:         now.Add(-time.Minute).Unix(),
		EndAt:           now.Add(time.Hour).Unix(),
		Modes:           []string{"normal", "challenge"},
		RewardRulesJson: testRewardRules,
		TopN:            10,
	})
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	seasonID := created.GetSeason().GetSeasonId()

	// 非 verified 事件不写入、不触发风控。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "b-unverified", PlayerID: 42, StageID: 1, Stars: 3, Ticks: 10, Verified: false, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle unverified: %v", err)
	}
	// 败局事件（stars=0）属于正常战斗结果，不应作为异常分数告警。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "b-lost", PlayerID: 42, StageID: 1, Stars: 0, Ticks: 900, Verified: true, Won: false, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle lost: %v", err)
	}
	if env.mq.count(event.SubjectRiskEvent) != 0 {
		t.Fatalf("unexpected risk events before anomaly: %d", env.mq.count(event.SubjectRiskEvent))
	}
	if len(env.backend.scores) != 0 {
		t.Fatalf("unexpected score writes before valid event: %+v", env.backend.scores)
	}

	// 超过单场最大星级 3 的 verified 事件被拒并产出风控事件。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "b-cheat", PlayerID: 99, StageID: 1, Stars: 4, Ticks: 1, Verified: true, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle anomaly: %v", err)
	}
	if env.mq.count(event.SubjectRiskEvent) != 1 {
		t.Fatalf("risk events=%d want 1", env.mq.count(event.SubjectRiskEvent))
	}
	env.mq.mu.Lock()
	var riskEvt event.RiskEvent
	if err := json.Unmarshal(env.mq.published[0].data, &riskEvt); err != nil {
		env.mq.mu.Unlock()
		t.Fatalf("decode risk event: %v", err)
	}
	env.mq.mu.Unlock()
	if riskEvt.EventType != "rank_score_anomaly" || riskEvt.PlayerID != 99 {
		t.Fatalf("risk event unexpected: %+v", riskEvt)
	}

	// 正常结算事件：三名玩家分别以 3/2/1 星写入总星级榜，42 为 challenge 模式。
	valid := []event.BattleSettled{
		{BattleID: "b1", PlayerID: 42, StageID: 1, Stars: 3, Ticks: 100, Verified: true, Won: true, Mode: "challenge"},
		{BattleID: "b2", PlayerID: 43, StageID: 2, Stars: 2, Ticks: 200, Verified: true, Won: true, Mode: "normal"},
		{BattleID: "b3", PlayerID: 44, StageID: 3, Stars: 1, Ticks: 300, Verified: true, Won: true, Mode: "normal"},
	}
	for _, evt := range valid {
		if err := env.svc.HandleSettled(ctx, evt); err != nil {
			t.Fatalf("handle %s: %v", evt.BattleID, err)
		}
	}
	// 42 低星重放：总星级不回落，关卡榜不覆盖更高分。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "b1-low", PlayerID: 42, StageID: 1, Stars: 2, Ticks: 50, Verified: true, Won: true, Mode: "challenge",
	}); err != nil {
		t.Fatalf("handle low replay: %v", err)
	}

	// 总星级榜：按累计最佳星级降序，自身排名正确。
	total, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_TOTAL_STARS, Limit: 10, PlayerId: 43,
	})
	if err != nil {
		t.Fatalf("get total board: %v", err)
	}
	if len(total.GetEntries()) != 3 {
		t.Fatalf("total entries=%d want 3: %+v", len(total.GetEntries()), total.GetEntries())
	}
	wantTotal := []struct {
		pid   int64
		score int32
	}{{42, 3}, {43, 2}, {44, 1}}
	for i, want := range wantTotal {
		got := total.GetEntries()[i]
		if got.GetPlayerId() != want.pid || got.GetScore() != want.score || got.GetRank() != int32(i+1) {
			t.Fatalf("total entry[%d]=%+v want pid=%d score=%d rank=%d", i, got, want.pid, want.score, i+1)
		}
	}
	if total.GetSelfRank() != 2 || total.GetSelfScore() != 2 || total.GetSelfPlayerId() != 43 {
		t.Fatalf("total self unexpected: %+v", total)
	}

	// 关卡榜：42 的分数为 3*1_000_000-100，低星重放未覆盖。
	stageRep, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_STAGE, StageId: 1, Limit: 10, PlayerId: 42,
	})
	if err != nil {
		t.Fatalf("get stage board: %v", err)
	}
	if len(stageRep.GetEntries()) != 1 || stageRep.GetEntries()[0].GetPlayerId() != 42 ||
		stageRep.GetEntries()[0].GetScore() != 2_999_900 || stageRep.GetSelfRank() != 1 {
		t.Fatalf("stage board unexpected: %+v", stageRep)
	}

	// 挑战模式榜只包含 challenge 模式玩家，normal 模式不写模式榜。
	challenge, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_MODE, Mode: "challenge", Limit: 10,
	})
	if err != nil {
		t.Fatalf("get challenge board: %v", err)
	}
	if len(challenge.GetEntries()) != 1 || challenge.GetEntries()[0].GetPlayerId() != 42 {
		t.Fatalf("challenge board unexpected: %+v", challenge.GetEntries())
	}
	normal, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_MODE, Mode: "normal", Limit: 10,
	})
	if err != nil {
		t.Fatalf("get normal board: %v", err)
	}
	if len(normal.GetEntries()) != 0 {
		t.Fatalf("normal mode board should be empty: %+v", normal.GetEntries())
	}

	// 旧接口无 season 参数：当前赛季生效时返回赛季榜并带自身排名。
	top, err := env.svc.GetTop(ctx, &rankv1.GetTopRequest{StageId: 1, Limit: 5, PlayerId: 42})
	if err != nil {
		t.Fatalf("get top: %v", err)
	}
	if top.GetSeasonId() != seasonID || len(top.GetEntries()) != 1 ||
		top.GetSelfRank() != 1 || top.GetSelfScore() != 2_999_900 {
		t.Fatalf("get top unexpected: %+v", top)
	}
	if env.wallet.balances["gold"] != 0 {
		t.Fatalf("season should not settle before end_at, gold=%d", env.wallet.balances["gold"])
	}
}

// TestHandleSettledTotalStarsLimitKeepsHashClean 验证总星级超过上限时拒绝写入且不污染
// 玩家已累计的最佳星级 Hash，后续未超限的正常通关仍可写入。
func TestHandleSettledTotalStarsLimitKeepsHashClean(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	env.svc.cfg.MaxTotalStars = 4
	ctx := context.Background()
	created, err := env.svc.CreateSeason(ctx, &rankv1.CreateSeasonRequest{
		Name:            "S-limit",
		StartAt:         now.Add(-time.Minute).Unix(),
		EndAt:           now.Add(time.Hour).Unix(),
		Modes:           []string{"normal"},
		RewardRulesJson: testRewardRules,
		TopN:            10,
	})
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	seasonID := created.GetSeason().GetSeasonId()

	// 第一关 3 星：正常写入，累计 3 星。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "limit-1", PlayerID: 7, StageID: 1, Stars: 3, Ticks: 10, Verified: true, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle first stage: %v", err)
	}
	// 第二关 3 星：3+3=6 超过上限 4，拒绝并产出风控事件；
	// 第二关星级不得写入 Hash，总星榜保持 3。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "limit-2", PlayerID: 7, StageID: 2, Stars: 3, Ticks: 10, Verified: true, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle exceeded stage: %v", err)
	}
	if env.mq.count(event.SubjectRiskEvent) != 1 {
		t.Fatalf("risk events=%d want 1", env.mq.count(event.SubjectRiskEvent))
	}
	if got := env.backend.stageStars[seasonID][7][2]; got != 0 {
		t.Fatalf("rejected stage 2 stars polluted hash: %d", got)
	}
	if got := env.backend.scores[store.SeasonTotalStarsKey(seasonID)][7]; got != 3 {
		t.Fatalf("total stars after rejection=%d want 3", got)
	}
	// 第二关 1 星：3+1=4 未超限，仍可正常写入，证明拒绝未污染玩家状态。
	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "limit-3", PlayerID: 7, StageID: 2, Stars: 1, Ticks: 10, Verified: true, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle valid stage after rejection: %v", err)
	}
	if got := env.backend.stageStars[seasonID][7][2]; got != 1 {
		t.Fatalf("stage 2 stars=%d want 1", got)
	}
	if got := env.backend.scores[store.SeasonTotalStarsKey(seasonID)][7]; got != 4 {
		t.Fatalf("total stars after valid update=%d want 4", got)
	}
	if env.mq.count(event.SubjectRiskEvent) != 1 {
		t.Fatalf("valid update should not emit risk events, got %d", env.mq.count(event.SubjectRiskEvent))
	}
}

// TestLegacyFallbackWithoutSeason 验证没有任何赛季配置时，写榜与查询保持旧 key 兼容。
func TestLegacyFallbackWithoutSeason(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	ctx := context.Background()

	if err := env.svc.HandleSettled(ctx, event.BattleSettled{
		BattleID: "legacy-1", PlayerID: 7, StageID: 1, Stars: 2, Ticks: 10, Verified: true, Won: true, Mode: "normal",
	}); err != nil {
		t.Fatalf("handle legacy: %v", err)
	}
	if got := env.backend.scores[store.LegacyStageKey(1)][7]; got != 1_999_990 {
		t.Fatalf("legacy score=%d want 1999990 (scores=%+v)", got, env.backend.scores)
	}
	rep, err := env.svc.GetTop(ctx, &rankv1.GetTopRequest{StageId: 1, Limit: 5, PlayerId: 7})
	if err != nil {
		t.Fatalf("get top legacy: %v", err)
	}
	if rep.GetSeasonId() != 0 || len(rep.GetEntries()) != 1 || rep.GetEntries()[0].GetPlayerId() != 7 ||
		rep.GetSelfRank() != 1 || rep.GetSelfScore() != 1_999_990 {
		t.Fatalf("legacy get top unexpected: %+v", rep)
	}
	if _, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound without seasons, got %v", err)
	}
}

// TestUpdateSeasonStatus 验证管理端启用/下架赛季：
// 仅支持 active/disabled，disabled 不参与当前赛季选择与到期扫描，手动结算被拒；
// 可重新启用恢复，已结算赛季不可再修改。
func TestUpdateSeasonStatus(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	ctx := context.Background()
	created, err := env.svc.CreateSeason(ctx, &rankv1.CreateSeasonRequest{
		Name:            "S-status",
		StartAt:         now.Add(-2 * time.Hour).Unix(),
		EndAt:           now.Add(-time.Hour).Unix(),
		Modes:           []string{"normal", "challenge"},
		RewardRulesJson: testRewardRules,
		TopN:            10,
	})
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	seasonID := created.GetSeason().GetSeasonId()

	// 非法状态与不存在的赛季。
	if _, err := env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: seasonID, Status: "paused"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid status code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: 999999, Status: "disabled"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing season code=%v want NotFound", status.Code(err))
	}

	// 到期未结算的 active 赛季会被到期扫描选中。
	due, err := env.repo.ListDueSeasons(ctx, now.Unix())
	if err != nil || len(due) != 1 || due[0].SeasonID != seasonID {
		t.Fatalf("due seasons before disable: %+v err=%v", due, err)
	}
	if got := env.svc.currentSeason(now); got != nil {
		t.Fatalf("expired season should not be current: %+v", got)
	}

	// 下架后不再参与到期自动结算，重复下架幂等。
	rep, err := env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: seasonID, Status: "disabled"})
	if err != nil || rep.GetSeason().GetStatus() != model.SeasonStatusDisabled {
		t.Fatalf("disable season: %+v err=%v", rep, err)
	}
	rep, err = env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: seasonID, Status: "disabled"})
	if err != nil || rep.GetSeason().GetStatus() != model.SeasonStatusDisabled {
		t.Fatalf("idempotent disable: %+v err=%v", rep, err)
	}
	due, err = env.repo.ListDueSeasons(ctx, now.Unix())
	if err != nil || len(due) != 0 {
		t.Fatalf("disabled season should not be due: %+v err=%v", due, err)
	}
	// 下架赛季不能被管理端手动结算。
	if _, err := env.svc.SettleSeason(ctx, &rankv1.SettleSeasonRequest{SeasonId: seasonID}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("settle disabled season code=%v err=%v want FailedPrecondition", status.Code(err), err)
	}

	// 重新启用后恢复到期结算资格。
	rep, err = env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: seasonID, Status: "active"})
	if err != nil || rep.GetSeason().GetStatus() != model.SeasonStatusActive {
		t.Fatalf("re-enable season: %+v err=%v", rep, err)
	}
	due, err = env.repo.ListDueSeasons(ctx, now.Unix())
	if err != nil || len(due) != 1 {
		t.Fatalf("re-enabled season should be due: %+v err=%v", due, err)
	}

	// 正常结算后赛季为 settled，任何状态修改都应被拒。
	if _, err := env.svc.SettleSeason(ctx, &rankv1.SettleSeasonRequest{SeasonId: seasonID}); err != nil {
		t.Fatalf("settle season: %v", err)
	}
	if _, err := env.svc.UpdateSeasonStatus(ctx, &rankv1.UpdateSeasonStatusRequest{SeasonId: seasonID, Status: "disabled"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disable settled season code=%v want FailedPrecondition", status.Code(err))
	}
}

// TestSeasonSettlementIdempotentAndSnapshots 验证：
//   - 发奖失败时赛季保持 active、记录 pending 与失败次数，快照幂等写入；
//   - 后台到期扫描重试成功后金币/钻石/经验/道具只发一次，赛季置 settled；
//   - 重复手动结算不再发奖，历史快照分页结果稳定。
func TestSeasonSettlementIdempotentAndSnapshots(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	ctx := context.Background()

	created, err := env.svc.CreateSeason(ctx, &rankv1.CreateSeasonRequest{
		Name:            "S2 结算赛季",
		StartAt:         now.Add(-time.Hour).Unix(),
		EndAt:           now.Add(10 * time.Second).Unix(),
		Modes:           []string{"normal", "challenge"},
		RewardRulesJson: testRewardRules,
		TopN:            10,
	})
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	seasonID := created.GetSeason().GetSeasonId()

	events := []event.BattleSettled{
		{BattleID: "s1", PlayerID: 42, StageID: 1, Stars: 3, Ticks: 0, Verified: true, Won: true, Mode: "challenge"},
		{BattleID: "s2", PlayerID: 43, StageID: 2, Stars: 2, Ticks: 100, Verified: true, Won: true, Mode: "normal"},
		{BattleID: "s3", PlayerID: 44, StageID: 3, Stars: 1, Ticks: 200, Verified: true, Won: true, Mode: "normal"},
	}
	for _, evt := range events {
		if err := env.svc.HandleSettled(ctx, evt); err != nil {
			t.Fatalf("handle %s: %v", evt.BattleID, err)
		}
	}
	// 未结束前手动结算应拒绝。
	if _, err := env.svc.SettleSeason(ctx, &rankv1.SettleSeasonRequest{SeasonId: seasonID}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settle before end should FailedPrecondition, got %v", err)
	}

	// 跳过赛季结束时间，并让第一次金币入账失败，模拟下游短暂故障。
	*env.now = now.Add(20 * time.Second)
	env.wallet.failOnce = true
	if _, err := env.svc.SettleSeason(ctx, &rankv1.SettleSeasonRequest{SeasonId: seasonID}); status.Code(err) != codes.Internal {
		t.Fatalf("first settle should fail Internal, got %v", err)
	}
	row, err := env.repo.GetSeason(ctx, seasonID)
	if err != nil || row == nil {
		t.Fatalf("reload season: row=%+v err=%v", row, err)
	}
	if row.Status != model.SeasonStatusActive {
		t.Fatalf("season status=%s want active after failed reward", row.Status)
	}
	rewardRow, err := env.repo.GetSeasonReward(ctx, seasonID, 42)
	if err != nil || rewardRow == nil {
		t.Fatalf("load pending reward: row=%+v err=%v", rewardRow, err)
	}
	if rewardRow.Status != model.RewardStatusPending || rewardRow.RetryCount != 1 || rewardRow.LastError == "" {
		t.Fatalf("reward row unexpected after failure: %+v", rewardRow)
	}
	if env.wallet.balances["gold"] != 0 {
		t.Fatalf("gold should not be credited on failed settle: %d", env.wallet.balances["gold"])
	}

	// 后台到期扫描重试成功（无 Redis 时跳过分布式锁直接执行）。
	env.svc.settleDueSeasons(ctx, *env.now)
	row, err = env.repo.GetSeason(ctx, seasonID)
	if err != nil || row == nil {
		t.Fatalf("reload settled season: row=%+v err=%v", row, err)
	}
	if row.Status != model.SeasonStatusSettled || row.SettledAt == 0 {
		t.Fatalf("season not settled after retry: %+v", row)
	}
	// 排名：42 第 1（100 金 10 钻 5 经验 2 道具），43 第 2（50 金），44 未命中奖励。
	if env.wallet.balances["gold"] != 150 || env.wallet.balances["diamond"] != 10 {
		t.Fatalf("wallet balances unexpected: %+v", env.wallet.balances)
	}
	if env.player.expByBiz[formatBizID(seasonID, 42, ":exp")] != 5 {
		t.Fatalf("exp reward unexpected: %+v", env.player.expByBiz)
	}
	if env.inv.counts[1] != 2 {
		t.Fatalf("item reward unexpected: %+v", env.inv.counts)
	}
	if env.wallet.seen["rank_season_reward|"+formatBizID(seasonID, 42, "")+"|gold"] != true {
		t.Fatalf("gold biz id not used: %+v", env.wallet.seen)
	}

	// 手动重复结算返回 already settled，不再重复发奖。
	again, err := env.svc.SettleSeason(ctx, &rankv1.SettleSeasonRequest{SeasonId: seasonID})
	if err != nil {
		t.Fatalf("repeat settle: %v", err)
	}
	if !again.GetOk() || again.GetReason() != "already settled" {
		t.Fatalf("repeat settle reply unexpected: %+v", again)
	}
	if env.wallet.balances["gold"] != 150 || env.inv.counts[1] != 2 {
		t.Fatalf("repeat settle duplicated rewards: wallet=%+v items=%+v", env.wallet.balances, env.inv.counts)
	}

	// 历史快照分页：总星级榜 3 行；第 1 页 2 行、第 2 页 1 行，名次连续。
	page1, err := env.svc.ListSeasonSnapshots(ctx, &rankv1.ListSeasonSnapshotsRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_TOTAL_STARS, Page: 1, PageSize: 2,
	})
	if err != nil {
		t.Fatalf("list snapshots page1: %v", err)
	}
	if page1.GetTotal() != 3 || len(page1.GetEntries()) != 2 ||
		page1.GetEntries()[0].GetPlayerId() != 42 || page1.GetEntries()[1].GetPlayerId() != 43 {
		t.Fatalf("page1 unexpected: %+v", page1)
	}
	page2, err := env.svc.ListSeasonSnapshots(ctx, &rankv1.ListSeasonSnapshotsRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_TOTAL_STARS, Page: 2, PageSize: 2,
	})
	if err != nil {
		t.Fatalf("list snapshots page2: %v", err)
	}
	if len(page2.GetEntries()) != 1 || page2.GetEntries()[0].GetPlayerId() != 44 {
		t.Fatalf("page2 unexpected: %+v", page2)
	}
	// 模式榜快照只含 challenge 的 42。
	modeSnap, err := env.svc.ListSeasonSnapshots(ctx, &rankv1.ListSeasonSnapshotsRequest{
		SeasonId: seasonID, Board: rankv1.RankBoard_RANK_BOARD_MODE, Mode: "challenge", Page: 1, PageSize: 10,
	})
	if err != nil {
		t.Fatalf("list mode snapshots: %v", err)
	}
	if modeSnap.GetTotal() != 1 || modeSnap.GetEntries()[0].GetPlayerId() != 42 {
		t.Fatalf("mode snapshots unexpected: %+v", modeSnap)
	}
	// 结算后 active_only 列表不再包含该赛季。
	active, err := env.svc.ListSeasons(ctx, &rankv1.ListSeasonsRequest{ActiveOnly: true})
	if err != nil {
		t.Fatalf("list active seasons: %v", err)
	}
	for _, s := range active.GetSeasons() {
		if s.GetSeasonId() == seasonID {
			t.Fatalf("settled season still listed active: %+v", s)
		}
	}
}

// TestCreateSeasonValidation 验证赛季配置校验不会写入非法赛季。
func TestCreateSeasonValidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	env := newTestRankEnv(t, now)
	ctx := context.Background()

	cases := []struct {
		name string
		req  *rankv1.CreateSeasonRequest
		code codes.Code
	}{
		{
			name: "overlap reward ranges",
			req: &rankv1.CreateSeasonRequest{
				Name: "bad", StartAt: now.Unix(), EndAt: now.Unix() + 100, TopN: 10,
				RewardRulesJson: `[{"rank_from":1,"rank_to":3,"reward":{"gold":1}},{"rank_from":3,"rank_to":5,"reward":{"gold":2}}]`,
			},
			code: codes.InvalidArgument,
		},
		{
			name: "unsupported mode",
			req: &rankv1.CreateSeasonRequest{
				Name: "bad", StartAt: now.Unix(), EndAt: now.Unix() + 100, Modes: []string{"pvp"},
			},
			code: codes.InvalidArgument,
		},
		{
			name: "invalid stage range",
			req: &rankv1.CreateSeasonRequest{
				Name: "bad", StartAt: now.Unix(), EndAt: now.Unix() + 100, StageMin: 5, StageMax: 2,
			},
			code: codes.InvalidArgument,
		},
		{
			name: "end before start",
			req: &rankv1.CreateSeasonRequest{
				Name: "bad", StartAt: now.Unix() + 100, EndAt: now.Unix() + 50,
			},
			code: codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		if _, err := env.svc.CreateSeason(ctx, tc.req); status.Code(err) != tc.code {
			t.Fatalf("%s: code=%v want %v (err=%v)", tc.name, status.Code(err), tc.code, err)
		}
	}
	rows, err := env.repo.ListSeasons(ctx)
	if err != nil {
		t.Fatalf("list seasons: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("invalid seasons persisted: %+v", rows)
	}
	// 指定重复 season_id 应返回 AlreadyExists。
	okReq := &rankv1.CreateSeasonRequest{
		SeasonId: 9001, Name: "ok", StartAt: now.Unix(), EndAt: now.Unix() + 100,
	}
	if _, err := env.svc.CreateSeason(ctx, okReq); err != nil {
		t.Fatalf("create ok season: %v", err)
	}
	if _, err := env.svc.CreateSeason(ctx, okReq); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate season code=%v want AlreadyExists", status.Code(err))
	}
	// 非法 board 查询返回参数错误。
	if _, err := env.svc.GetSeasonRank(ctx, &rankv1.GetSeasonRankRequest{
		SeasonId: 9001, Board: rankv1.RankBoard_RANK_BOARD_STAGE,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("stage board without stage_id code=%v want InvalidArgument", status.Code(err))
	}
}

func formatBizID(seasonID, playerID int64, suffix string) string {
	return "rank_season:" + strconv.FormatInt(seasonID, 10) + ":" + strconv.FormatInt(playerID, 10) + suffix
}
