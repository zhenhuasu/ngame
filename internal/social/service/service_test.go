package service

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/repo"
	"ngame/pkg/config"
	"ngame/pkg/idgen"
)

// fakeAccountClient 模拟账号状态查询：sessions 中不存在的账号返回 Exists=false，
// 便于验证好友申请、聊天与助战对不存在/封禁/禁言账号的边界处理。
type fakeAccountClient struct {
	accountv1.AccountClient
	mu       sync.Mutex
	sessions map[int64]*accountv1.SessionInfo
	err      error
}

func (f *fakeAccountClient) GetSession(_ context.Context, req *accountv1.GetSessionRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if sess, ok := f.sessions[req.GetPlayerId()]; ok {
		return sess, nil
	}
	return &accountv1.SessionInfo{PlayerId: req.GetPlayerId(), Exists: false}, nil
}

// fakeWalletClient 模拟 wallet 的幂等账本语义：同一 biz_id 重复 Credit/Debit 只记账一次并返回 duplicate。
type fakeWalletClient struct {
	walletv1.WalletClient
	mu         sync.Mutex
	balances   map[string]int64
	credited   map[string]bool
	debited    map[string]bool
	credits    []*walletv1.CreditRequest
	debits     []*walletv1.DebitRequest
	creditErr  error
	debitErr   error
	balanceErr error
}

func newFakeWallet() *fakeWalletClient {
	return &fakeWalletClient{
		balances: map[string]int64{},
		credited: map[string]bool{},
		debited:  map[string]bool{},
	}
}

func balanceKey(playerID int64, currency string) string {
	if currency == "" {
		currency = "gold"
	}
	return itoa(playerID) + ":" + currency
}

func (f *fakeWalletClient) setBalance(playerID int64, currency string, amount int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances[balanceKey(playerID, currency)] = amount
}

func (f *fakeWalletClient) balance(playerID int64, currency string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balances[balanceKey(playerID, currency)]
}

func (f *fakeWalletClient) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.credits = append(f.credits, req)
	if f.creditErr != nil {
		return nil, f.creditErr
	}
	key := balanceKey(req.GetPlayerId(), req.GetCurrency())
	if f.credited[req.GetBizId()] {
		return &walletv1.BalanceReply{
			PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(),
			Balance: f.balances[key], Duplicate: true,
		}, nil
	}
	f.credited[req.GetBizId()] = true
	f.balances[key] += req.GetAmount()
	return &walletv1.BalanceReply{
		PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Balance: f.balances[key],
	}, nil
}

func (f *fakeWalletClient) Debit(_ context.Context, req *walletv1.DebitRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.debits = append(f.debits, req)
	if f.debitErr != nil {
		return nil, f.debitErr
	}
	key := balanceKey(req.GetPlayerId(), req.GetCurrency())
	if f.debited[req.GetBizId()] {
		return &walletv1.BalanceReply{
			PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(),
			Balance: f.balances[key], Duplicate: true,
		}, nil
	}
	if f.balances[key] < req.GetAmount() {
		return nil, status.Error(codes.FailedPrecondition, "insufficient balance")
	}
	f.debited[req.GetBizId()] = true
	f.balances[key] -= req.GetAmount()
	return &walletv1.BalanceReply{
		PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Balance: f.balances[key],
	}, nil
}

func (f *fakeWalletClient) GetBalance(_ context.Context, req *walletv1.GetBalanceRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.balanceErr != nil {
		return nil, f.balanceErr
	}
	return &walletv1.BalanceReply{
		PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(),
		Balance: f.balances[balanceKey(req.GetPlayerId(), req.GetCurrency())],
	}, nil
}

// fakePlayerClient 模拟玩家资料与 AddReward，支持按 ID 返回预设档案或错误。
type fakePlayerClient struct {
	playerv1.PlayerClient
	mu       sync.Mutex
	profiles map[int64]*playerv1.PlayerProfile
	rewards  []*playerv1.AddRewardRequest
	getErr   error
	err      error
}

func (f *fakePlayerClient) GetProfile(_ context.Context, req *playerv1.GetProfileRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	if p, ok := f.profiles[req.GetPlayerId()]; ok {
		return p, nil
	}
	return nil, status.Error(codes.NotFound, "player not found")
}

func (f *fakePlayerClient) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.rewards = append(f.rewards, req)
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// fakeConfigClient 返回预设助战配置或错误，用于验证配置禁用、降级与白名单截断。
type fakeConfigClient struct {
	configv1.ConfigClient
	assist *configv1.AssistConfigInfo
	err    error
}

func (f *fakeConfigClient) GetAssistConfig(_ context.Context, _ *configv1.GetAssistConfigRequest, _ ...grpc.CallOption) (*configv1.AssistConfigInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.assist != nil {
		return f.assist, nil
	}
	return &configv1.AssistConfigInfo{}, nil
}

// fakeBattleClient 模拟 battle.Start，记录携带的 Boss 上下文并返回固定开局结果。
type fakeBattleClient struct {
	battlev1.BattleClient
	mu      sync.Mutex
	lastReq *battlev1.StartRequest
	starts  []*battlev1.StartRequest
	err     error
}

func (f *fakeBattleClient) Start(_ context.Context, req *battlev1.StartRequest, _ ...grpc.CallOption) (*battlev1.StartReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = req
	f.starts = append(f.starts, req)
	if f.err != nil {
		return nil, f.err
	}
	return &battlev1.StartReply{
		BattleId: "battle-test-1", Seed: 12345, ConfigVersion: 1,
		ConfigJson: "{}", EngineVersion: 1,
	}, nil
}

// fakeInventoryClient 模拟玩家塔等级查询与道具发放。
type fakeInventoryClient struct {
	inventoryv1.InventoryClient
	mu     sync.Mutex
	towers map[int64][]*inventoryv1.TowerInfo
	getErr error
	items  []*inventoryv1.AddItemRequest
	err    error
}

func (f *fakeInventoryClient) GetTowers(_ context.Context, req *inventoryv1.GetTowersRequest, _ ...grpc.CallOption) (*inventoryv1.GetTowersReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &inventoryv1.GetTowersReply{Towers: f.towers[req.GetPlayerId()]}, nil
}

func (f *fakeInventoryClient) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.items = append(f.items, req)
	return &inventoryv1.AddItemReply{Ok: true}, nil
}

// fakeAdminClient 模拟 admin 服务端权限二次校验与审计写入。
type fakeAdminClient struct {
	adminv1.AdminClient
	mu       sync.Mutex
	perms    map[int64]map[string]bool
	authErr  error
	authReqs []*adminv1.AuthorizeAdminRequest
	audits   []*adminv1.RecordAuditRequest
	auditErr error
}

func (f *fakeAdminClient) AuthorizeAdmin(_ context.Context, req *adminv1.AuthorizeAdminRequest, _ ...grpc.CallOption) (*adminv1.AuthorizeAdminReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authReqs = append(f.authReqs, req)
	if f.authErr != nil {
		return nil, f.authErr
	}
	if req.GetOperatorId() <= 0 {
		return &adminv1.AuthorizeAdminReply{Ok: true}, nil
	}
	return &adminv1.AuthorizeAdminReply{Ok: f.perms[req.GetOperatorId()][req.GetPermission()]}, nil
}

func (f *fakeAdminClient) RecordAudit(_ context.Context, req *adminv1.RecordAuditRequest, _ ...grpc.CallOption) (*adminv1.RecordAuditReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, req)
	if f.auditErr != nil {
		return nil, f.auditErr
	}
	return &adminv1.RecordAuditReply{Id: int64(len(f.audits))}, nil
}

// testDeps 聚合 SQLite 社交仓储、服务实例与全部 fake 客户端。
type testDeps struct {
	db        *gorm.DB
	repo      *repo.Repository
	svc       *Service
	wallet    *fakeWalletClient
	account   *fakeAccountClient
	player    *fakePlayerClient
	configCli *fakeConfigClient
	battle    *fakeBattleClient
	inventory *fakeInventoryClient
	admin     *fakeAdminClient
	fixedNow  time.Time
}

// newTestDeps 构造使用临时 SQLite 文件与固定时钟的社交服务测试环境。
func newTestDeps(t *testing.T) *testDeps {
	t.Helper()
	return newTestDepsWithConfig(t, config.SocialConfig{})
}

func newTestDepsWithConfig(t *testing.T, cfg config.SocialConfig) *testDeps {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "social.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	d := &testDeps{
		db:        db,
		repo:      r,
		wallet:    newFakeWallet(),
		account:   &fakeAccountClient{sessions: map[int64]*accountv1.SessionInfo{}},
		player:    &fakePlayerClient{profiles: map[int64]*playerv1.PlayerProfile{}},
		configCli: &fakeConfigClient{},
		battle:    &fakeBattleClient{},
		inventory: &fakeInventoryClient{towers: map[int64][]*inventoryv1.TowerInfo{}},
		admin:     &fakeAdminClient{perms: map[int64]map[string]bool{}},
		fixedNow:  time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
	}
	d.svc = New(r, nil, idgen.NewSnowflake(1), d.wallet, d.configCli, d.battle, d.player,
		d.account, d.admin, d.inventory, nil, cfg, zap.NewNop())
	d.svc.now = func() time.Time { return d.fixedNow }
	return d
}

// seedPlayer 写入一个存在且正常的账号与玩家资料。
func (d *testDeps) seedPlayer(ids ...int64) {
	for _, id := range ids {
		d.account.sessions[id] = &accountv1.SessionInfo{PlayerId: id, Exists: true, Status: 0}
		d.player.profiles[id] = &playerv1.PlayerProfile{PlayerId: id, Nickname: "玩家" + itoa(id), Level: 10}
	}
}

// fakeRedis 是只实现社交服务实际用到命令的内存版 Redis 替身，
// 用于在无外部依赖的单测中验证配额计数、缓存列表与 Boss Lua 脚本结果。
type fakeRedis struct {
	redis.UniversalClient
	mu       sync.Mutex
	counters map[string]int64
	lists    map[string][]string
	kv       map[string]string
	zsets    map[string]map[string]int64
	err      error
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{
		counters: map[string]int64{},
		lists:    map[string][]string{},
		kv:       map[string]string{},
		zsets:    map[string]map[string]int64{},
	}
}

func (f *fakeRedis) EvalSha(ctx context.Context, _ string, _ []string, _ ...interface{}) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	cmd.SetErr(redis.ErrNoScript)
	return cmd
}

// Eval 按脚本内容区分两类 Lua：聊天/配额 INCR 脚本与 Boss HP/排行脚本。
func (f *fakeRedis) Eval(ctx context.Context, script string, keys []string, args ...interface{}) *redis.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewCmd(ctx)
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	if len(keys) == 0 {
		cmd.SetVal(int64(0))
		return cmd
	}
	// 分布式锁释放脚本：token 一致才删除 key。
	if strings.Contains(script, "del") {
		var deleted int64
		if cur, ok := f.kv[keys[0]]; ok && cur == toString(args[0]) {
			delete(f.kv, keys[0])
			deleted = 1
		}
		cmd.SetVal(deleted)
		return cmd
	}
	if strings.Contains(script, "ZINCRBY") {
		hp, _ := strconv.ParseInt(toString(args[0]), 10, 64)
		damage, _ := strconv.ParseInt(toString(args[1]), 10, 64)
		player := toString(args[3])
		if curRaw, ok := f.kv[keys[0]]; ok {
			if cur, err := strconv.ParseInt(curRaw, 10, 64); err == nil && cur < hp {
				hp = cur
			}
		}
		f.kv[keys[0]] = strconv.FormatInt(hp, 10)
		if damage > 0 {
			if f.zsets[keys[1]] == nil {
				f.zsets[keys[1]] = map[string]int64{}
			}
			f.zsets[keys[1]][player] += damage
		}
		cmd.SetVal(hp)
		return cmd
	}
	f.counters[keys[0]]++
	cmd.SetVal(f.counters[keys[0]])
	return cmd
}

func toString(v interface{}) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	default:
		return ""
	}
}

func (f *fakeRedis) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewIntResult(0, f.err)
	}
	var n int64
	for _, k := range keys {
		if _, ok := f.lists[k]; ok {
			delete(f.lists, k)
			n++
		}
		if _, ok := f.kv[k]; ok {
			delete(f.kv, k)
			n++
		}
	}
	return redis.NewIntResult(n, nil)
}

func (f *fakeRedis) Decr(ctx context.Context, key string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewIntResult(0, f.err)
	}
	f.counters[key]--
	return redis.NewIntResult(f.counters[key], nil)
}

func (f *fakeRedis) Get(ctx context.Context, key string) *redis.StringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewStringResult("", f.err)
	}
	if v, ok := f.kv[key]; ok {
		return redis.NewStringResult(v, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func (f *fakeRedis) LRange(ctx context.Context, key string, start, stop int64) *redis.StringSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewStringSliceResult(nil, f.err)
	}
	items := append([]string(nil), f.lists[key]...)
	if len(items) == 0 {
		return redis.NewStringSliceResult([]string{}, nil)
	}
	l := int64(len(items))
	if start < 0 {
		start = l + start
	}
	if stop < 0 {
		stop = l + stop
	}
	if start < 0 {
		start = 0
	}
	if stop >= l {
		stop = l - 1
	}
	if start > stop || start >= l {
		return redis.NewStringSliceResult([]string{}, nil)
	}
	return redis.NewStringSliceResult(items[start:stop+1], nil)
}

func (f *fakeRedis) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewBoolResult(false, f.err)
	}
	if _, ok := f.kv[key]; ok {
		return redis.NewBoolResult(false, nil)
	}
	f.kv[key] = toString(value)
	return redis.NewBoolResult(true, nil)
}

func (f *fakeRedis) ZRevRangeWithScores(ctx context.Context, key string, start, stop int64) *redis.ZSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redis.NewZSliceCmdResult(nil, f.err)
	}
	zset := f.zsets[key]
	members := make([]string, 0, len(zset))
	for m := range zset {
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool {
		if zset[members[i]] != zset[members[j]] {
			return zset[members[i]] > zset[members[j]]
		}
		return members[i] < members[j]
	})
	result := make([]redis.Z, 0, len(members))
	for _, m := range members {
		result = append(result, redis.Z{Score: float64(zset[m]), Member: m})
	}
	if start < 0 {
		start = 0
	}
	if int(start) >= len(result) || start > stop {
		return redis.NewZSliceCmdResult([]redis.Z{}, nil)
	}
	end := stop
	if int(end) >= len(result) {
		end = int64(len(result) - 1)
	}
	return redis.NewZSliceCmdResult(result[start:end+1], nil)
}

func (f *fakeRedis) Pipeline() redis.Pipeliner {
	return &fakePipeliner{r: f}
}

// fakePipeliner 让缓存写入命令立即落到 fakeRedis，Exec 仅返回收集到的错误。
type fakePipeliner struct {
	redis.Pipeliner
	r    *fakeRedis
	errs []error
}

func (p *fakePipeliner) RPush(ctx context.Context, key string, values ...interface{}) *redis.IntCmd {
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if p.r.err != nil {
		return redis.NewIntResult(0, p.r.err)
	}
	for _, v := range values {
		p.r.lists[key] = append(p.r.lists[key], toString(v))
	}
	return redis.NewIntResult(int64(len(p.r.lists[key])), nil)
}

func (p *fakePipeliner) LTrim(ctx context.Context, key string, start, stop int64) *redis.StatusCmd {
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if p.r.err != nil {
		return redis.NewStatusResult("", p.r.err)
	}
	items := p.r.lists[key]
	l := int64(len(items))
	if start < 0 {
		start = l + start
	}
	if start < 0 {
		start = 0
	}
	if stop < 0 {
		stop = l + stop
	}
	if start > stop || start >= l {
		p.r.lists[key] = nil
	} else {
		if stop >= l {
			stop = l - 1
		}
		p.r.lists[key] = items[start : stop+1]
	}
	return redis.NewStatusResult("OK", nil)
}

func (p *fakePipeliner) Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}

func (p *fakePipeliner) Exec(ctx context.Context) ([]redis.Cmder, error) {
	return nil, nil
}
