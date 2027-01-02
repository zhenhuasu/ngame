package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/repo"
	"ngame/internal/testkit"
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
	db := testkit.OpenSQLite(t, "social.db")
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
