package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/engine"
	"ngame/internal/arena/model"
	"ngame/internal/arena/repo"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
)

// ===== 测试替身 =====

// fakeWallet 记录发奖流水并按 (biz_id, currency) 模拟幂等余额，用于验证赛季发奖幂等。
type fakeWallet struct {
	walletv1.WalletClient
	mu      sync.Mutex
	credits map[string]int64
	fail    bool
}

func newFakeWallet() *fakeWallet { return &fakeWallet{credits: map[string]int64{}} }

func (f *fakeWallet) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("wallet boom")
	}
	key := req.GetBizId() + "|" + req.GetCurrency()
	if _, ok := f.credits[key]; !ok {
		f.credits[key] = req.GetAmount()
	}
	return &walletv1.BalanceReply{Balance: req.GetAmount(), Currency: req.GetCurrency()}, nil
}

// fakePlayer 提供玩家昵称与经验奖励幂等记录。
type fakePlayer struct {
	playerv1.PlayerClient
	mu      sync.Mutex
	rewards map[string]int64
	fail    bool
}

func newFakePlayer() *fakePlayer { return &fakePlayer{rewards: map[string]int64{}} }

func (f *fakePlayer) GetProfile(_ context.Context, req *playerv1.GetProfileRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId(), Nickname: fmt.Sprintf("玩家%d", req.GetPlayerId())}, nil
}

func (f *fakePlayer) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("player boom")
	}
	if _, ok := f.rewards[req.GetBizId()]; !ok {
		f.rewards[req.GetBizId()] = req.GetExp()
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// fakeInventory 保存各玩家真实防御塔库存与道具发放幂等记录。
type fakeInventory struct {
	inventoryv1.InventoryClient
	mu      sync.Mutex
	towers  map[int64][]*inventoryv1.TowerInfo
	items   map[string]int64
	addFail bool
}

func newFakeInventory() *fakeInventory {
	return &fakeInventory{towers: map[int64][]*inventoryv1.TowerInfo{}, items: map[string]int64{}}
}

func (f *fakeInventory) GetTowers(_ context.Context, req *inventoryv1.GetTowersRequest, _ ...grpc.CallOption) (*inventoryv1.GetTowersReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := append([]*inventoryv1.TowerInfo{}, f.towers[req.GetPlayerId()]...)
	return &inventoryv1.GetTowersReply{Towers: list}, nil
}

func (f *fakeInventory) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addFail {
		return nil, errors.New("inventory boom")
	}
	if _, ok := f.items[req.GetBizId()]; !ok {
		f.items[req.GetBizId()] = req.GetCount()
	}
	return &inventoryv1.AddItemReply{Ok: true}, nil
}

// fakeConfig 提供固定关卡配置与版本。
type fakeConfig struct {
	configv1.ConfigClient
	cfg     engine.Config
	version int32
}

func (f *fakeConfig) GetStage(_ context.Context, _ *configv1.GetStageRequest, _ ...grpc.CallOption) (*configv1.StageReply, error) {
	raw, err := json.Marshal(f.cfg)
	if err != nil {
		return nil, err
	}
	return &configv1.StageReply{Version: f.version, ConfigJson: string(raw)}, nil
}

// fakeBattle 记录 arena 开局请求并返回稳定战斗 ID；fail 时模拟下游不可用。
type fakeBattle struct {
	battlev1.BattleClient
	mu    sync.Mutex
	calls []*battlev1.StartArenaRequest
	next  int
	fail  bool
}

func (f *fakeBattle) StartArena(_ context.Context, req *battlev1.StartArenaRequest, _ ...grpc.CallOption) (*battlev1.StartReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.fail {
		return nil, errors.New("battle boom")
	}
	f.next++
	return &battlev1.StartReply{
		BattleId:      fmt.Sprintf("battle-%d", f.next),
		Seed:          req.GetSeed(),
		ConfigVersion: req.GetConfigVersion(),
		ConfigJson:    req.GetConfigJson(),
		EngineVersion: engine.EngineVersionMechanics,
	}, nil
}

// fakeAdmin 模拟 RBAC 二次鉴权与审计记录保存。
type fakeAdmin struct {
	adminv1.AdminClient
	mu     sync.Mutex
	perms  map[int64]map[string]bool
	audits []*adminv1.RecordAuditRequest
}

func (f *fakeAdmin) AuthorizeAdmin(_ context.Context, req *adminv1.AuthorizeAdminRequest, _ ...grpc.CallOption) (*adminv1.AuthorizeAdminReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := f.perms[req.GetOperatorId()][req.GetPermission()]
	return &adminv1.AuthorizeAdminReply{Ok: ok}, nil
}

func (f *fakeAdmin) RecordAudit(_ context.Context, req *adminv1.RecordAuditRequest, _ ...grpc.CallOption) (*adminv1.RecordAuditReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, req)
	return &adminv1.RecordAuditReply{}, nil
}

// publishedMsg 是 fakeBroker 记录的消息。
type publishedMsg struct {
	subject string
	key     string
	data    []byte
}

// fakeBroker 实现 broker.Broker 接口，仅记录发布消息用于风控事件断言。
type fakeBroker struct {
	mu        sync.Mutex
	published []publishedMsg
	fail      bool
}

func (f *fakeBroker) Publish(_ context.Context, subject, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("mq boom")
	}
	f.published = append(f.published, publishedMsg{subject: subject, key: key, data: append([]byte{}, data...)})
	return nil
}

func (f *fakeBroker) Subscribe(context.Context, string, string, func(context.Context, []byte) error) error {
	return nil
}

func (f *fakeBroker) Close() {}

var _ broker.Broker = (*fakeBroker)(nil)

// fakeRedis 实现限流/锁/排行所需的最小 Redis 命令集：分布式锁 SetNX+Eval 与 ZAdd。
type fakeRedis struct {
	redis.UniversalClient
	mu    sync.Mutex
	kv    map[string]string
	zsets map[string]map[string]float64
	fail  bool
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{kv: map[string]string{}, zsets: map[string]map[string]float64{}}
}

func (f *fakeRedis) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewBoolCmd(ctx)
	if f.fail {
		cmd.SetErr(errors.New("redis boom"))
		return cmd
	}
	if _, ok := f.kv[key]; ok {
		cmd.SetVal(false)
		return cmd
	}
	f.kv[key] = fmt.Sprint(value)
	cmd.SetVal(true)
	return cmd
}

func (f *fakeRedis) EvalSha(ctx context.Context, _ string, _ []string, _ ...interface{}) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	cmd.SetErr(redis.ErrNoScript)
	return cmd
}

func (f *fakeRedis) Eval(ctx context.Context, _ string, keys []string, _ ...interface{}) *redis.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewCmd(ctx)
	if len(keys) == 0 {
		cmd.SetVal(int64(0))
		return cmd
	}
	if _, ok := f.kv[keys[0]]; ok {
		delete(f.kv, keys[0])
		cmd.SetVal(int64(1))
		return cmd
	}
	cmd.SetVal(int64(0))
	return cmd
}

func (f *fakeRedis) ZAdd(ctx context.Context, key string, members ...redis.Z) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewIntCmd(ctx)
	if f.fail {
		cmd.SetErr(errors.New("redis boom"))
		return cmd
	}
	if f.zsets[key] == nil {
		f.zsets[key] = map[string]float64{}
	}
	var added int64
	for _, m := range members {
		member := fmt.Sprint(m.Member)
		if _, ok := f.zsets[key][member]; !ok {
			added++
		}
		f.zsets[key][member] = m.Score
	}
	cmd.SetVal(added)
	return cmd
}

// ===== 测试环境 =====

// testDeps 聚合 arena 服务单测所需的内存 DB、替身客户端与固定时钟。
type testDeps struct {
	svc    *Service
	repo   *repo.Repository
	wallet *fakeWallet
	player *fakePlayer
	inv    *fakeInventory
	config *fakeConfig
	battle *fakeBattle
	admin  *fakeAdmin
	mq     *fakeBroker
	rdb    *fakeRedis

	nowMu sync.Mutex
	fixed time.Time
}

// newTestDeps 构造使用 sqlite 临时文件与默认配置的测试环境。
func newTestDeps(t *testing.T) *testDeps {
	t.Helper()
	return newTestDepsWithConfig(t, config.ArenaConfig{})
}

// newTestDepsWithConfig 允许测试覆盖竞技场配置（如反作弊阈值与每日次数）。
func newTestDepsWithConfig(t *testing.T, cfg config.ArenaConfig) *testDeps {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "arena.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	stage := engine.DefaultStage()
	stage.Skills = []engine.SkillConfig{
		{ID: 7, Name: "箭雨", Damage: 20, CooldownTicks: 10, TargetMode: engine.SkillTargetSelf},
	}
	d := &testDeps{
		repo:   r,
		wallet: newFakeWallet(),
		player: newFakePlayer(),
		inv:    newFakeInventory(),
		config: &fakeConfig{cfg: stage, version: 1},
		battle: &fakeBattle{},
		admin:  &fakeAdmin{perms: map[int64]map[string]bool{}},
		mq:     &fakeBroker{},
		rdb:    newFakeRedis(),
	}
	d.fixed = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	d.svc = New(r, d.rdb, idgen.NewSnowflake(1), d.wallet, d.config, d.battle, d.player,
		d.inv, d.admin, d.mq, cfg, zap.NewNop())
	d.svc.now = func() time.Time {
		d.nowMu.Lock()
		defer d.nowMu.Unlock()
		return d.fixed
	}
	return d
}

// advance 推进测试时钟，用于验证每日次数、每日防守上限与赛季到期。
func (d *testDeps) advance(delta time.Duration) {
	d.nowMu.Lock()
	defer d.nowMu.Unlock()
	d.fixed = d.fixed.Add(delta)
}

// seedTowers 为玩家写入库存防御塔。
func (d *testDeps) seedTowers(playerID int64, towers ...*inventoryv1.TowerInfo) {
	d.inv.towers[playerID] = towers
}

// activeSeasonReq 构造一个在当前时钟内可挑战的赛季请求。
func (d *testDeps) activeSeasonReq(name string, daily int32) *arenav1.AdminCreateSeasonRequest {
	now := d.svc.now().Unix()
	return &arenav1.AdminCreateSeasonRequest{
		Name: name, StartAt: now - 3600, EndAt: now + 3600, StageId: 1,
		DailyChallenges: daily,
		RewardRulesJson: `[{"rank_from":1,"rank_to":1,"reward":{"gold":100,"diamond":10,"exp":5,"items":[{"item_id":7,"count":2}]}}]`,
		TopN:            10,
	}
}

// createSeason 通过管理端逻辑创建一个有效赛季并返回。
func (d *testDeps) createSeason(t *testing.T, req *arenav1.AdminCreateSeasonRequest) *arenav1.ArenaSeason {
	t.Helper()
	season, err := d.svc.AdminCreateSeason(context.Background(), req)
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	return season
}

// startChallenge 执行一次开局并返回响应。
func (d *testDeps) startChallenge(t *testing.T, seasonID, attacker, defender int64) *arenav1.StartChallengeReply {
	t.Helper()
	reply, err := d.svc.StartChallenge(context.Background(), &arenav1.StartChallengeRequest{
		PlayerId: attacker, OpponentId: defender, SeasonId: seasonID,
	})
	if err != nil {
		t.Fatalf("start challenge: %v", err)
	}
	return reply
}

// settle 构造挑战结算事件并调用消费逻辑。
func (d *testDeps) settle(t *testing.T, ch *model.Challenge, won bool, ticks int32) error {
	t.Helper()
	return d.svc.HandleChallengeSettled(context.Background(), event.ArenaChallengeSettled{
		ChallengeID: ch.ChallengeID, BattleID: ch.BattleID,
		AttackerID: ch.AttackerID, DefenderID: ch.DefenderID,
		Won: won, Verified: true, Ticks: ticks,
		DestroyedTowers: 2, DefenseBaseHP: 100,
	})
}

// listSnapshots 直接查询赛季快照表，按名次升序返回。
func listSnapshots(t *testing.T, d *testDeps, seasonID int64) []model.SeasonSnapshot {
	t.Helper()
	var rows []model.SeasonSnapshot
	if err := d.repo.DB().Where("season_id = ?", seasonID).Order("board_rank ASC").Find(&rows).Error; err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	return rows
}

// ===== 测试用例 =====

// TestSaveDefenseUsesInventoryLevels 验证防守阵容以库存真实塔等级为准，并拒绝非法槽位/技能与未拥有塔。
func TestSaveDefenseUsesInventoryLevels(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	season := d.createSeason(t, d.activeSeasonReq("S1", 10))
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 2})
	d.seedTowers(1002)

	// 客户端伪造 level=99，应被库存真实等级 2 覆盖。
	def, err := d.svc.SaveDefense(ctx, &arenav1.SaveDefenseRequest{
		PlayerId: 1001, SeasonId: season.SeasonId,
		Towers:   []*arenav1.DefenseTower{{SlotId: 1, TowerId: 1, Level: 99}, {SlotId: 0, TowerId: 1, Level: 1}},
		SkillIds: []int32{7, 7},
	})
	if err != nil {
		t.Fatalf("save defense: %v", err)
	}
	if def.GetVersion() != 1 || len(def.GetTowers()) != 2 {
		t.Fatalf("defense unexpected: %+v", def)
	}
	// 槽位按升序稳定保存且等级被覆盖；重复技能去重。
	if def.Towers[0].GetSlotId() != 0 || def.Towers[0].GetLevel() != 2 || def.Towers[1].GetSlotId() != 1 {
		t.Fatalf("defense towers unexpected: %+v", def.Towers)
	}
	if len(def.GetSkillIds()) != 1 || def.GetSkillIds()[0] != 7 {
		t.Fatalf("defense skills unexpected: %+v", def.GetSkillIds())
	}

	// 再次保存递增版本，旧版本保留。
	def2, err := d.svc.SaveDefense(ctx, &arenav1.SaveDefenseRequest{
		PlayerId: 1001, SeasonId: season.SeasonId,
		Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 1, Level: 1}},
	})
	if err != nil || def2.GetVersion() != 2 {
		t.Fatalf("save second defense: %+v err=%v", def2, err)
	}
	old, err := d.repo.GetDefenseVersion(ctx, season.SeasonId, 1001, 1)
	if err != nil || old == nil {
		t.Fatalf("old defense version should be retained: %+v err=%v", old, err)
	}

	// 非法请求逐项校验。
	bad := []struct {
		name string
		req  *arenav1.SaveDefenseRequest
		code codes.Code
	}{
		{"slot out of range", &arenav1.SaveDefenseRequest{PlayerId: 1001, SeasonId: season.SeasonId,
			Towers: []*arenav1.DefenseTower{{SlotId: 99, TowerId: 1}}}, codes.InvalidArgument},
		{"unknown tower", &arenav1.SaveDefenseRequest{PlayerId: 1001, SeasonId: season.SeasonId,
			Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 9}}}, codes.InvalidArgument},
		{"duplicate slot", &arenav1.SaveDefenseRequest{PlayerId: 1001, SeasonId: season.SeasonId,
			Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 1}, {SlotId: 0, TowerId: 1}}}, codes.InvalidArgument},
		{"unknown skill", &arenav1.SaveDefenseRequest{PlayerId: 1001, SeasonId: season.SeasonId,
			Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 1}}, SkillIds: []int32{123}}, codes.InvalidArgument},
		{"no towers", &arenav1.SaveDefenseRequest{PlayerId: 1001, SeasonId: season.SeasonId}, codes.InvalidArgument},
		{"tower not owned", &arenav1.SaveDefenseRequest{PlayerId: 1002, SeasonId: season.SeasonId,
			Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 1}}}, codes.FailedPrecondition},
	}
	for _, tc := range bad {
		if _, err := d.svc.SaveDefense(ctx, tc.req); status.Code(err) != tc.code {
			t.Fatalf("%s: code=%v want=%v err=%v", tc.name, status.Code(err), tc.code, err)
		}
	}

	// 未配置赛季时间窗（已结束）拒绝保存。
	expired := d.activeSeasonReq("expired", 10)
	expired.Name = "S2"
	expired.SeasonId = 9001
	expired.EndAt = d.svc.now().Unix() - 1
	d.createSeason(t, expired)
	if _, err := d.svc.SaveDefense(ctx, &arenav1.SaveDefenseRequest{
		PlayerId: 1001, SeasonId: 9001, Towers: []*arenav1.DefenseTower{{SlotId: 0, TowerId: 1}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expired season save want FailedPrecondition got %v", err)
	}
}

// TestStartChallengeCounterAndRollback 验证开局扣次数、battle 失败回滚、次数耗尽拒绝以及生成配置含防守快照。
func TestStartChallengeCounterAndRollback(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	season := d.createSeason(t, &arenav1.AdminCreateSeasonRequest{
		Name: "S-open", StartAt: d.svc.now().Unix() - 3600, EndAt: d.svc.now().Unix() + 3600,
		StageId: 1, DailyChallenges: 1,
	})
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 3})
	d.seedTowers(1002, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})

	// battle 不可用时扣减次数后回滚，玩家不损失次数。
	d.battle.fail = true
	if _, err := d.svc.StartChallenge(ctx, &arenav1.StartChallengeRequest{
		PlayerId: 1001, OpponentId: 1002, SeasonId: season.SeasonId,
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("battle down want Unavailable got %v", err)
	}
	if used, err := d.repo.GetDailyCounter(ctx, season.SeasonId, 1001, d.svc.today()); err != nil || used != 0 {
		t.Fatalf("counter should rollback to 0, used=%d err=%v", used, err)
	}
	d.battle.fail = false

	// 挑战自己非法。
	if _, err := d.svc.StartChallenge(ctx, &arenav1.StartChallengeRequest{
		PlayerId: 1001, OpponentId: 1001, SeasonId: season.SeasonId,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("self challenge want InvalidArgument got %v", err)
	}

	reply := d.startChallenge(t, season.SeasonId, 1001, 1002)
	if reply.GetBattleId() == "" || reply.GetChallengeId() <= 0 || reply.GetConfigJson() == "" {
		t.Fatalf("start reply unexpected: %+v", reply)
	}
	// 返回的有效配置必须是 arena 模式，且防守塔使用对手库存真实等级。
	var effective engine.Config
	if err := json.Unmarshal([]byte(reply.GetConfigJson()), &effective); err != nil {
		t.Fatalf("parse effective config: %v", err)
	}
	if effective.Mode != engine.ModeArena || effective.EngineVersion != engine.EngineVersionMechanics {
		t.Fatalf("effective config mode/version unexpected: %+v", effective)
	}
	if effective.Arena == nil || len(effective.Arena.DefenderTowers) != 1 ||
		effective.Arena.DefenderTowers[0].Level != 1 || len(effective.Arena.AttackerUnits) == 0 {
		t.Fatalf("arena config unexpected: %+v", effective.Arena)
	}
	if err := effective.Validate(); err != nil {
		t.Fatalf("effective config should validate: %v", err)
	}

	// 有效配置可被本地引擎真实模拟，且服务端重放一致（双端确定性）。
	actions := []engine.Action{
		{Tick: 0, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 5, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 10, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 15, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
	}
	result := engine.Run(reply.GetSeed(), effective, actions)
	if _, ok := engine.Verify(reply.GetSeed(), effective, actions, result); !ok {
		t.Fatalf("engine replay should match for arena config")
	}

	if used, err := d.repo.GetDailyCounter(ctx, season.SeasonId, 1001, d.svc.today()); err != nil || used != 1 {
		t.Fatalf("counter want 1, got %d err=%v", used, err)
	}
	ch, err := d.repo.GetChallenge(ctx, reply.GetChallengeId())
	if err != nil || ch == nil || ch.Status != model.ChallengeStatusPending || ch.BattleID != reply.GetBattleId() {
		t.Fatalf("challenge row unexpected: %+v err=%v", ch, err)
	}
	// 开局请求传给 battle 的配置与 seed 必须与返回一致。
	if len(d.battle.calls) == 0 || d.battle.calls[len(d.battle.calls)-1].GetConfigJson() != reply.GetConfigJson() ||
		d.battle.calls[len(d.battle.calls)-1].GetArenaChallengeId() != reply.GetChallengeId() {
		t.Fatalf("battle request mismatch: %+v", d.battle.calls)
	}

	// 每日次数耗尽后拒绝，且不调用 battle。
	callsBefore := len(d.battle.calls)
	if _, err := d.svc.StartChallenge(ctx, &arenav1.StartChallengeRequest{
		PlayerId: 1001, OpponentId: 1002, SeasonId: season.SeasonId,
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("daily limit want ResourceExhausted got %v", err)
	}
	if len(d.battle.calls) != callsBefore {
		t.Fatalf("battle should not be called when daily limit reached")
	}

	// 次日重置次数。
	d.advance(24 * time.Hour)
	if used, err := d.repo.GetDailyCounter(ctx, season.SeasonId, 1001, d.svc.today()); err != nil || used != 0 {
		t.Fatalf("next day counter want 0, got %d err=%v", used, err)
	}
}

// TestSettleChallengeRatingsIdempotencyAndRisk 验证结算积分（胜+20/败-10 保底 0）、防守收益每日上限、幂等与风控事件。
func TestSettleChallengeRatingsIdempotencyAndRisk(t *testing.T) {
	d := newTestDepsWithConfig(t, config.ArenaConfig{
		DefaultDailyChallenges: 200,
		AnomalyMinSamples:      1,
		AnomalyWinRatePercent:  100,
		AnomalyFastWinTicks:    20,
	})
	ctx := context.Background()
	seasonReq := d.activeSeasonReq("S-rating", 200)
	// 赛季窗口覆盖跨天测试（验证次日防守收益上限重置）。
	seasonReq.EndAt = d.svc.now().Add(72 * time.Hour).Unix()
	season := d.createSeason(t, seasonReq)
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 2})
	d.seedTowers(1002, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})

	// 首场攻击方胜（普通时长，不触发短时击破）。
	r1 := d.startChallenge(t, season.SeasonId, 1001, 1002)
	ch1, _ := d.repo.GetChallenge(ctx, r1.GetChallengeId())
	if err := d.settle(t, ch1, true, 100); err != nil {
		t.Fatalf("settle win: %v", err)
	}
	a, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	b, _ := d.repo.GetRating(ctx, season.SeasonId, 1002)
	if a == nil || a.Rating != 1020 || a.Wins != 1 {
		t.Fatalf("attacker rating after win unexpected: %+v", a)
	}
	if b == nil || b.Rating != 1000 || b.DefenseLosses != 1 || b.Losses != 0 {
		t.Fatalf("defender rating after loss unexpected: %+v", b)
	}
	if got := d.rdb.zsets[leaderboardKey(season.SeasonId)]["1001"]; got != 1020 {
		t.Fatalf("leaderboard attacker score want 1020 got %v", got)
	}
	settled, _ := d.repo.GetChallenge(ctx, r1.GetChallengeId())
	if settled.Status != model.ChallengeStatusSettled || !settled.AttackerWon || settled.AttackerRatingDelta != 20 {
		t.Fatalf("settled challenge unexpected: %+v", settled)
	}

	// 重复事件严格幂等：积分与流水不变。
	if err := d.settle(t, ch1, true, 100); err != nil {
		t.Fatalf("duplicate settle: %v", err)
	}
	a2, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	if a2.Rating != 1020 || a2.Wins != 1 {
		t.Fatalf("duplicate settle changed rating: %+v", a2)
	}
	// 伪造的 battle_id 事件被忽略。
	if err := d.svc.HandleChallengeSettled(ctx, event.ArenaChallengeSettled{
		ChallengeID: ch1.ChallengeID, BattleID: "battle-other", Won: false, Verified: true,
	}); err != nil {
		t.Fatalf("mismatch battle should be ignored: %v", err)
	}
	a3, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	if a3.Rating != 1020 {
		t.Fatalf("battle mismatch event changed rating: %+v", a3)
	}

	// 短时击破触发 fast_win 风控事件。
	r2 := d.startChallenge(t, season.SeasonId, 1001, 1002)
	ch2, _ := d.repo.GetChallenge(ctx, r2.GetChallengeId())
	if err := d.settle(t, ch2, true, 10); err != nil {
		t.Fatalf("settle fast win: %v", err)
	}
	seenFast, seenHigh := false, false
	for _, m := range d.mq.published {
		if m.subject != event.SubjectRiskEvent {
			continue
		}
		var payload event.RiskEvent
		if err := json.Unmarshal(m.data, &payload); err == nil {
			if payload.EventType == "arena_fast_win" {
				seenFast = true
			}
			if payload.EventType == "arena_high_win_rate" {
				seenHigh = true
			}
		}
	}
	if !seenFast || !seenHigh {
		t.Fatalf("risk events expected fast_win & high_win_rate, published=%+v", d.mq.published)
	}

	// 防守胜利：挑战方扣 10，防守方 +5 且计入当日防守收益。
	r3 := d.startChallenge(t, season.SeasonId, 1001, 1002)
	ch3, _ := d.repo.GetChallenge(ctx, r3.GetChallengeId())
	if err := d.settle(t, ch3, false, 100); err != nil {
		t.Fatalf("settle defense win: %v", err)
	}
	a4, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	b4, _ := d.repo.GetRating(ctx, season.SeasonId, 1002)
	if a4.Rating != 1030 || a4.Losses != 1 {
		t.Fatalf("attacker after loss unexpected: %+v", a4)
	}
	if b4.Rating != 1005 || b4.DefenseWins != 1 || b4.Wins != 0 {
		t.Fatalf("defender after defense win unexpected: %+v", b4)
	}
	start, end := dayRange(d.svc.now())
	if earned, err := d.repo.SumDefenseWinToday(ctx, season.SeasonId, 1002, start, end); err != nil || earned != 5 {
		t.Fatalf("defense earned want 5 got %d err=%v", earned, err)
	}

	// 持续防守成功达到每日上限 50 后不再加分。
	for i := 0; i < 10; i++ {
		r := d.startChallenge(t, season.SeasonId, 1001, 1002)
		ch, _ := d.repo.GetChallenge(ctx, r.GetChallengeId())
		if err := d.settle(t, ch, false, 100); err != nil {
			t.Fatalf("settle loop %d: %v", i, err)
		}
	}
	bAfter, _ := d.repo.GetRating(ctx, season.SeasonId, 1002)
	if bAfter.Rating != 1050 {
		t.Fatalf("defender should be capped at +50 daily (5 from r3 + 45 loop), rating=%d (want 1050)", bAfter.Rating)
	}
	if earned, _ := d.repo.SumDefenseWinToday(ctx, season.SeasonId, 1002, start, end); earned != 50 {
		t.Fatalf("defense earned should cap at 50, got %d", earned)
	}
	// 次日重新计算上限。
	d.advance(24 * time.Hour)
	rNext := d.startChallenge(t, season.SeasonId, 1001, 1002)
	chNext, _ := d.repo.GetChallenge(ctx, rNext.GetChallengeId())
	if err := d.settle(t, chNext, false, 100); err != nil {
		t.Fatalf("settle next day: %v", err)
	}
	bNext, _ := d.repo.GetRating(ctx, season.SeasonId, 1002)
	if bNext.Rating != 1055 {
		t.Fatalf("defender next day should gain 5, rating=%d", bNext.Rating)
	}

	// 挑战失败扣分保底 0：将 attacker 压到 0 后仍不出现负分。
	for i := 0; i < 100; i++ {
		r := d.startChallenge(t, season.SeasonId, 1001, 1002)
		ch, _ := d.repo.GetChallenge(ctx, r.GetChallengeId())
		if err := d.settle(t, ch, false, 100); err != nil {
			t.Fatalf("settle to floor %d: %v", i, err)
		}
	}
	floor, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	if floor.Rating != 0 {
		t.Fatalf("attacker rating should floor at 0, got %d", floor.Rating)
	}

	// Verified=false 事件将挑战标记失败且不改积分。
	rBad := d.startChallenge(t, season.SeasonId, 1001, 1002)
	if err := d.svc.HandleChallengeSettled(ctx, event.ArenaChallengeSettled{
		ChallengeID: rBad.GetChallengeId(), BattleID: rBad.GetBattleId(),
		Verified: false, Reason: "replay mismatch",
	}); err != nil {
		t.Fatalf("rejected event: %v", err)
	}
	failed, _ := d.repo.GetChallenge(ctx, rBad.GetChallengeId())
	if failed.Status != model.ChallengeStatusFailed {
		t.Fatalf("rejected challenge should be failed: %+v", failed)
	}
	floor2, _ := d.repo.GetRating(ctx, season.SeasonId, 1001)
	if floor2.Rating != 0 {
		t.Fatalf("rejected event should not change rating: %+v", floor2)
	}
}

// TestAdminSeasonValidationAndAudit 验证赛季管理端权限二次校验、参数默认/非法校验、状态流转与审计落库。
func TestAdminSeasonValidationAndAudit(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.admin.perms[6001] = map[string]bool{"ops:write": true, "ops:read": true}
	d.admin.perms[6002] = map[string]bool{"ops:read": true}

	req := d.activeSeasonReq("S-admin", 0)
	req.OperatorId, req.Operator, req.RequestId = 6002, "reader", "req-1"
	if _, err := d.svc.AdminCreateSeason(ctx, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("read-only admin create want PermissionDenied got %v", err)
	}
	if len(d.admin.audits) != 0 {
		t.Fatalf("authorize failure should not write audit: %+v", d.admin.audits)
	}
	// 读权限可以查询列表。
	if _, err := d.svc.AdminListSeasons(ctx, &arenav1.AdminListSeasonsRequest{
		OperatorId: 6002, Operator: "reader",
	}); err != nil {
		t.Fatalf("list seasons with read perm: %v", err)
	}

	// 非法参数逐项覆盖，并保留 failed 审计。
	bad := []struct {
		name string
		mod  func(r *arenav1.AdminCreateSeasonRequest)
	}{
		{"empty name", func(r *arenav1.AdminCreateSeasonRequest) { r.Name = "  " }},
		{"bad time", func(r *arenav1.AdminCreateSeasonRequest) { r.StartAt, r.EndAt = r.EndAt, r.StartAt }},
		{"no stage", func(r *arenav1.AdminCreateSeasonRequest) { r.StageId = 0 }},
		{"negative win", func(r *arenav1.AdminCreateSeasonRequest) { r.WinPoints = -1 }},
		{"negative def win", func(r *arenav1.AdminCreateSeasonRequest) { r.DefenseWinPoints = -1 }},
		{"negative cap", func(r *arenav1.AdminCreateSeasonRequest) { r.DefenseDailyCap = -1 }},
		{"bad reward json", func(r *arenav1.AdminCreateSeasonRequest) { r.RewardRulesJson = "{bad" }},
		{"overlap reward", func(r *arenav1.AdminCreateSeasonRequest) {
			r.RewardRulesJson = `[{"rank_from":1,"rank_to":3,"reward":{"gold":1}},{"rank_from":3,"rank_to":5,"reward":{"gold":2}}]`
		}},
	}
	for i, tc := range bad {
		r := d.activeSeasonReq(fmt.Sprintf("bad-%d", i), 10)
		tc.mod(r)
		r.OperatorId, r.Operator, r.RequestId = 6001, "writer", fmt.Sprintf("bad-%d", i)
		if _, err := d.svc.AdminCreateSeason(ctx, r); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: want InvalidArgument got %v", tc.name, err)
		}
	}
	failedAudits := 0
	for _, a := range d.admin.audits {
		if a.GetAction() == "arena.season.create" && a.GetResult() == "failed" && a.GetOperatorId() == 6001 {
			failedAudits++
		}
	}
	if failedAudits != len(bad) {
		t.Fatalf("failed create audits want %d got %d", len(bad), failedAudits)
	}

	// 正常创建：未传参数填充产品默认规则。
	okReq := d.activeSeasonReq("S-main", 0)
	okReq.SeasonId = 5001
	okReq.OperatorId, okReq.Operator, okReq.RequestId = 6001, "writer", "create-1"
	season, err := d.svc.AdminCreateSeason(ctx, okReq)
	if err != nil {
		t.Fatalf("create season: %v", err)
	}
	if season.SeasonId != 5001 || season.Status != model.SeasonStatusActive ||
		season.DailyChallenges != 10 || season.WinPoints != 20 || season.LosePoints != -10 ||
		season.DefenseWinPoints != 5 || season.DefenseDailyCap != 50 {
		t.Fatalf("season defaults unexpected: %+v", season)
	}
	// 重复 season_id 创建拒绝。
	dup := d.activeSeasonReq("dup", 10)
	dup.SeasonId = 5001
	dup.OperatorId, dup.Operator = 6001, "writer"
	if _, err := d.svc.AdminCreateSeason(ctx, dup); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate season want AlreadyExists got %v", err)
	}
	// 成功审计带真实操作人与 request_id。
	foundSuccess := false
	for _, a := range d.admin.audits {
		if a.GetAction() == "arena.season.create" && a.GetResult() == "success" &&
			a.GetOperatorId() == 6001 && a.GetOperator() == "writer" && a.GetRequestId() == "create-1" &&
			a.GetTargetId() == 5001 {
			foundSuccess = true
		}
	}
	if !foundSuccess {
		t.Fatalf("success create audit missing: %+v", d.admin.audits)
	}

	// 状态流转校验。
	for _, badStatus := range []string{"", "settled"} {
		if _, err := d.svc.AdminUpdateSeasonStatus(ctx, &arenav1.AdminUpdateSeasonStatusRequest{
			SeasonId: 5001, Status: badStatus, OperatorId: 6001, Operator: "writer",
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("status %q want InvalidArgument got %v", badStatus, err)
		}
	}
	if _, err := d.svc.AdminUpdateSeasonStatus(ctx, &arenav1.AdminUpdateSeasonStatusRequest{
		SeasonId: 999999, Status: "disabled", OperatorId: 6001, Operator: "writer",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing season status want NotFound got %v", err)
	}
	disabled, err := d.svc.AdminUpdateSeasonStatus(ctx, &arenav1.AdminUpdateSeasonStatusRequest{
		SeasonId: 5001, Status: "disabled", OperatorId: 6001, Operator: "writer", RequestId: "status-1",
	})
	if err != nil || disabled.Status != model.SeasonStatusDisabled {
		t.Fatalf("disable season: %+v err=%v", disabled, err)
	}
	// 下架赛季不可发起挑战。
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})
	d.seedTowers(1002, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})
	if _, err := d.svc.StartChallenge(ctx, &arenav1.StartChallengeRequest{
		PlayerId: 1001, OpponentId: 1002, SeasonId: 5001,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disabled season challenge want FailedPrecondition got %v", err)
	}
	// active_only 列表只返回 active；重新启用后出现。
	activeList, err := d.svc.AdminListSeasons(ctx, &arenav1.AdminListSeasonsRequest{ActiveOnly: true, OperatorId: 6001, Operator: "writer"})
	if err != nil || len(activeList.Seasons) != 0 {
		t.Fatalf("active_only should hide disabled: %+v err=%v", activeList, err)
	}
	if _, err := d.svc.AdminUpdateSeasonStatus(ctx, &arenav1.AdminUpdateSeasonStatusRequest{
		SeasonId: 5001, Status: "active", OperatorId: 6001, Operator: "writer",
	}); err != nil {
		t.Fatalf("re-enable season: %v", err)
	}
	activeList, _ = d.svc.AdminListSeasons(ctx, &arenav1.AdminListSeasonsRequest{ActiveOnly: true, OperatorId: 6001, Operator: "writer"})
	if len(activeList.Seasons) != 1 || activeList.Seasons[0].SeasonId != 5001 {
		t.Fatalf("active list unexpected: %+v", activeList.Seasons)
	}
	// 状态变更审计存在。
	statusAudits := 0
	for _, a := range d.admin.audits {
		if a.GetAction() == "arena.season.status" && a.GetRequestId() == "status-1" && a.GetResult() == "success" {
			statusAudits++
		}
	}
	if statusAudits != 1 {
		t.Fatalf("status audit want 1 got %d", statusAudits)
	}
}

// TestSeasonSettlementAndRewardRetry 验证赛季结算锁、到期校验、快照、幂等发奖与失败奖励后台重试。
func TestSeasonSettlementAndRewardRetry(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.admin.perms[6001] = map[string]bool{"ops:write": true, "ops:read": true}
	season := d.createSeason(t, d.activeSeasonReq("S-settle", 50))
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 2})
	d.seedTowers(1002, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})

	// 产生名次：1001 胜 1002 → 1001 第一名，1002 第二名。
	r := d.startChallenge(t, season.SeasonId, 1001, 1002)
	ch, _ := d.repo.GetChallenge(ctx, r.GetChallengeId())
	if err := d.settle(t, ch, true, 100); err != nil {
		t.Fatalf("settle: %v", err)
	}

	// 未结束不可手动结算。
	settleReq := &arenav1.AdminSettleSeasonRequest{
		SeasonId: season.SeasonId, OperatorId: 6001, Operator: "writer", RequestId: "settle-1",
	}
	if _, err := d.svc.AdminSettleSeason(ctx, settleReq); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settle before end want FailedPrecondition got %v", err)
	}

	// 推进到赛季结束后先模拟 wallet 故障：结算失败但保留 pending/failed 奖励记录且赛季不标记 settled。
	d.advance(2 * time.Hour)
	d.wallet.fail = true
	if _, err := d.svc.AdminSettleSeason(ctx, settleReq); status.Code(err) != codes.Internal {
		t.Fatalf("settle with wallet failure want Internal got %v", err)
	}
	cur, _ := d.repo.GetSeason(ctx, season.SeasonId)
	if cur.Status != model.SeasonStatusActive {
		t.Fatalf("season should stay active after failed settle: %+v", cur)
	}
	// 快照已写入且重试幂等（积分榜快照只落一次）。
	snaps := listSnapshots(t, d, season.SeasonId)
	if len(snaps) != 2 {
		t.Fatalf("snapshots want 2 got %d", len(snaps))
	}

	// 恢复 wallet 后由后台任务重试：完成发奖并标记 settled。
	d.wallet.fail = false
	d.svc.settleDueOnce(ctx)
	cur, _ = d.repo.GetSeason(ctx, season.SeasonId)
	if cur.Status != model.SeasonStatusSettled || cur.SettledAt == 0 {
		t.Fatalf("season should be settled by background task: %+v", cur)
	}
	if snaps2 := listSnapshots(t, d, season.SeasonId); len(snaps2) != 2 {
		t.Fatalf("snapshot retry should stay idempotent, got %d", len(snaps2))
	}
	// 仅第一名获得奖励，发奖均带稳定 biz_id 幂等键。
	firstBiz := fmt.Sprintf("arena_season:%d:%d", season.SeasonId, 1001)
	secondBiz := fmt.Sprintf("arena_season:%d:%d", season.SeasonId, 1002)
	if d.wallet.credits[firstBiz+":gold|gold"] != 100 || d.wallet.credits[firstBiz+":diamond|diamond"] != 10 {
		t.Fatalf("rank1 wallet reward unexpected: %+v", d.wallet.credits)
	}
	if d.player.rewards[firstBiz+":exp"] != 5 {
		t.Fatalf("rank1 exp reward missing: %+v", d.player.rewards)
	}
	if d.inv.items[firstBiz+":item:7"] != 2 {
		t.Fatalf("rank1 item reward missing: %+v", d.inv.items)
	}
	if _, ok := d.wallet.credits[secondBiz+":gold|gold"]; ok {
		t.Fatalf("rank2 should not receive gold reward: %+v", d.wallet.credits)
	}
	// 已结算赛季重复结算直接幂等返回，不重复发奖。
	reply, err := d.svc.AdminSettleSeason(ctx, settleReq)
	if err != nil || !reply.GetOk() || reply.GetReason() != "already settled" {
		t.Fatalf("repeat settle reply unexpected: %+v err=%v", reply, err)
	}
	if len(d.wallet.credits) != 2 {
		t.Fatalf("duplicate settle should not re-credit: %+v", d.wallet.credits)
	}
	// 已结算赛季不能再改状态。
	if _, err := d.svc.AdminUpdateSeasonStatus(ctx, &arenav1.AdminUpdateSeasonStatusRequest{
		SeasonId: season.SeasonId, Status: "disabled", OperatorId: 6001, Operator: "writer",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settled season status change want FailedPrecondition got %v", err)
	}
	// 结算审计存在（包含失败与成功）。
	var failedAudit, successAudit bool
	for _, a := range d.admin.audits {
		if a.GetAction() != "arena.season.settle" {
			continue
		}
		if a.GetResult() == "failed" && a.GetRequestId() == "settle-1" {
			failedAudit = true
		}
		if a.GetResult() == "success" && a.GetRequestId() == "settle-1" && a.GetParamsJson() != "" {
			successAudit = true
		}
	}
	if !failedAudit || !successAudit {
		t.Fatalf("settle audits unexpected failed=%v success=%v", failedAudit, successAudit)
	}

	// 奖励重试任务：直接将完成态改为 pending 模拟历史未完成，settleDueOnce 按 biz_id 幂等补齐。
	rst, err := d.repo.ListPendingSeasonRewards(ctx, season.SeasonId, 10)
	if err != nil || len(rst) != 0 {
		t.Fatalf("completed rewards should not be pending: %+v err=%v", rst, err)
	}
	if err := d.repo.FailSeasonReward(ctx, season.SeasonId, 1001, "simulated", d.svc.now()); err != nil {
		t.Fatalf("mark reward failed: %v", err)
	}
	pending, _ := d.repo.ListPendingSeasonRewards(ctx, season.SeasonId, 10)
	if len(pending) != 1 {
		t.Fatalf("pending reward want 1 got %d", len(pending))
	}
	// 后台重试不会重复入账（wallet 以 biz_id 幂等）。
	creditsBefore := len(d.wallet.credits)
	d.svc.settleDueOnce(ctx)
	if len(d.wallet.credits) != creditsBefore {
		t.Fatalf("idempotent wallet retry should not create new credits")
	}
	if left, _ := d.repo.ListPendingSeasonRewards(ctx, season.SeasonId, 10); len(left) != 0 {
		t.Fatalf("retry should complete pending reward: %+v", left)
	}
}

// TestSeasonSettleLockBusy 验证多副本结算锁被占用时跳过，不推进赛季状态。
func TestSeasonSettleLockBusy(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.admin.perms[6001] = map[string]bool{"ops:write": true}
	season := d.createSeason(t, d.activeSeasonReq("S-lock", 10))
	d.advance(2 * time.Hour)
	// 预置锁 key 模拟其它实例持锁。
	d.rdb.kv[fmt.Sprintf("lock:arena:season_settle:%d", season.SeasonId)] = "other-instance"
	if _, err := d.svc.AdminSettleSeason(ctx, &arenav1.AdminSettleSeasonRequest{
		SeasonId: season.SeasonId, OperatorId: 6001, Operator: "writer",
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("locked settle want Aborted got %v", err)
	}
	// 后台任务遇到锁占用也跳过。
	d.svc.settleDueOnce(ctx)
	cur, _ := d.repo.GetSeason(ctx, season.SeasonId)
	if cur.Status != model.SeasonStatusActive {
		t.Fatalf("locked settle should not change status: %+v", cur)
	}
}

// TestQueriesAndReports 验证状态、对手、战报、排行榜与越权查询校验。
func TestQueriesAndReports(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	season := d.createSeason(t, d.activeSeasonReq("S-query", 5))
	d.seedTowers(1001, &inventoryv1.TowerInfo{TowerId: 1, Level: 2})
	d.seedTowers(1002, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})
	d.seedTowers(1003, &inventoryv1.TowerInfo{TowerId: 1, Level: 1})

	// 预留防守快照让玩家可被匹配：1002 未保存时自动按库存生成默认防守。
	r := d.startChallenge(t, season.SeasonId, 1001, 1002)
	ch, _ := d.repo.GetChallenge(ctx, r.GetChallengeId())
	if err := d.settle(t, ch, true, 100); err != nil {
		t.Fatalf("settle: %v", err)
	}

	// 状态：每日已用 1，剩余 4；积分 1020，排名第 1；默认防守存在。
	statusReply, err := d.svc.GetStatus(ctx, &arenav1.GetStatusRequest{PlayerId: 1001})
	if err != nil {
		t.Fatalf("get status: %v", err)
	}
	if statusReply.GetChallengesUsed() != 1 || statusReply.GetChallengesLeft() != 4 ||
		statusReply.GetRating().GetRating() != 1020 || statusReply.GetRating().GetRank() != 1 ||
		statusReply.GetDefense() == nil || statusReply.GetDefense().GetVersion() != 1 {
		t.Fatalf("status unexpected: %+v", statusReply)
	}
	// 对手列表不包含自己且带昵称与真实塔等级。
	opponents, err := d.svc.ListOpponents(ctx, &arenav1.ListOpponentsRequest{PlayerId: 1001, SeasonId: season.SeasonId, Limit: 10})
	if err != nil {
		t.Fatalf("list opponents: %v", err)
	}
	foundSelf, foundOpp := false, false
	for _, op := range opponents.GetOpponents() {
		if op.GetPlayerId() == 1001 {
			foundSelf = true
		}
		if op.GetPlayerId() == 1002 {
			foundOpp = true
			if op.GetNickname() == "" || len(op.GetTowers()) != 1 || op.GetTowers()[0].GetLevel() != 1 || op.GetRank() != 2 {
				t.Fatalf("opponent detail unexpected: %+v", op)
			}
		}
	}
	if foundSelf || !foundOpp {
		t.Fatalf("opponents unexpected self=%v opp=%v list=%+v", foundSelf, foundOpp, opponents.GetOpponents())
	}
	// 1003 尚未进入积分榜，可查询状态时自动创建初始积分。
	status3, err := d.svc.GetStatus(ctx, &arenav1.GetStatusRequest{PlayerId: 1003})
	if err != nil || status3.GetRating().GetRating() != 1000 || status3.GetChallengesLeft() != 5 {
		t.Fatalf("fresh status unexpected: %+v err=%v", status3, err)
	}

	// 战报：参与者可见，非参与者被拒；角色过滤生效。
	if _, err := d.svc.GetChallenge(ctx, &arenav1.GetChallengeRequest{PlayerId: 1003, ChallengeId: r.GetChallengeId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-participant challenge query want PermissionDenied got %v", err)
	}
	for _, tc := range []struct {
		player int64
		role   string
		want   int
	}{
		{1001, "attacker", 1}, {1001, "defender", 0}, {1002, "defender", 1}, {1002, "attacker", 0}, {1002, "", 1},
	} {
		reports, err := d.svc.ListReports(ctx, &arenav1.ListReportsRequest{
			PlayerId: tc.player, SeasonId: season.SeasonId, Role: tc.role,
		})
		if err != nil || len(reports.GetReports()) != tc.want {
			t.Fatalf("reports player=%d role=%q want=%d got=%d err=%v", tc.player, tc.role, tc.want, len(reports.GetReports()), err)
		}
	}
	// 排行榜：DB 名次与自身排名一致。
	rankReply, err := d.svc.GetRank(ctx, &arenav1.GetRankRequest{PlayerId: 1002, SeasonId: season.SeasonId, Limit: 10})
	if err != nil {
		t.Fatalf("get rank: %v", err)
	}
	if len(rankReply.GetEntries()) != 3 || rankReply.GetEntries()[0].GetPlayerId() != 1001 ||
		rankReply.GetSelfRank() != 2 || rankReply.GetSelfRating() != 1000 {
		t.Fatalf("rank reply unexpected: %+v", rankReply)
	}
	// 无活动赛季时返回 NotFound。
	if _, err := d.svc.GetStatus(ctx, &arenav1.GetStatusRequest{PlayerId: 1001, SeasonId: 123456}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing season status want NotFound got %v", err)
	}
}
