package service

import (
	"context"
	"encoding/json"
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

	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/engine"
	"ngame/internal/battle/model"
	"ngame/internal/battle/repo"
	"ngame/internal/battle/state"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
)

// fakeSocialClient 模拟 social.ResolveAssist 的允许/拒绝/异常返回。
type fakeSocialClient struct {
	socialv1.SocialClient
	reply *socialv1.ResolveAssistReply
	err   error
	calls int
	last  *socialv1.ResolveAssistRequest
}

func (f *fakeSocialClient) ResolveAssist(_ context.Context, req *socialv1.ResolveAssistRequest, _ ...grpc.CallOption) (*socialv1.ResolveAssistReply, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return f.reply, nil
}

// fakeBroker 捕获发布的事件用于断言 battle.settled 携带 Boss 上下文。
type fakeBroker struct {
	mu     sync.Mutex
	events []publishedEvent
}

type publishedEvent struct {
	subject string
	key     string
	data    []byte
}

func (f *fakeBroker) Publish(_ context.Context, subject, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, publishedEvent{subject: subject, key: key, data: append([]byte(nil), data...)})
	return nil
}

func (f *fakeBroker) Subscribe(context.Context, string, string, func(context.Context, []byte) error) error {
	return nil
}

func (f *fakeBroker) Close() {}

// fakeBattleRedis 是只覆盖 battle Start/Settle 所需命令（Set/Get/SetNX/Del/释放锁）的内存替身。
type fakeBattleRedis struct {
	redis.UniversalClient
	mu sync.Mutex
	kv map[string]string
}

func newFakeBattleRedis() *fakeBattleRedis {
	return &fakeBattleRedis{kv: map[string]string{}}
}

func (f *fakeBattleRedis) Set(_ context.Context, key string, value interface{}, _ time.Duration) *redis.StatusCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch v := value.(type) {
	case string:
		f.kv[key] = v
	case []byte:
		f.kv[key] = string(v)
	}
	return redis.NewStatusResult("OK", nil)
}

func (f *fakeBattleRedis) Get(_ context.Context, key string) *redis.StringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.kv[key]; ok {
		return redis.NewStringResult(v, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func (f *fakeBattleRedis) SetNX(_ context.Context, key string, value interface{}, _ time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.kv[key]; ok {
		return redis.NewBoolResult(false, nil)
	}
	if s, ok := value.(string); ok {
		f.kv[key] = s
	}
	return redis.NewBoolResult(true, nil)
}

func (f *fakeBattleRedis) Del(_ context.Context, keys ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, k := range keys {
		if _, ok := f.kv[k]; ok {
			delete(f.kv, k)
			n++
		}
	}
	return redis.NewIntResult(n, nil)
}

func (f *fakeBattleRedis) EvalSha(ctx context.Context, _ string, _ []string, _ ...interface{}) *redis.Cmd {
	cmd := redis.NewCmd(ctx)
	cmd.SetErr(redis.ErrNoScript)
	return cmd
}

func (f *fakeBattleRedis) Eval(ctx context.Context, _ string, keys []string, args ...interface{}) *redis.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := redis.NewCmd(ctx)
	if len(keys) == 1 && len(args) > 0 {
		if cur, ok := f.kv[keys[0]]; ok {
			if token, ok := args[0].(string); ok && cur == token {
				delete(f.kv, keys[0])
				cmd.SetVal(int64(1))
				return cmd
			}
		}
	}
	cmd.SetVal(int64(0))
	return cmd
}

// newStartTestService 构造支持 Start/Settle 的 battle 服务，使用真实 SQLite 与内存 Redis 替身。
func newStartTestService(t *testing.T, socialCli socialv1.SocialClient) (*Service, *fakeBroker, *fakeBattleConfig) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "battle.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	// 直接用 GORM AutoMigrate：repo.AutoMigrate 里的索引维护依赖 MySQL information_schema。
	if err := db.AutoMigrate(&model.BattleRecord{}, &model.RiskEvent{}); err != nil {
		t.Fatalf("migrate battle tables: %v", err)
	}
	stageJSON, err := json.Marshal(engine.DefaultStage())
	if err != nil {
		t.Fatalf("marshal default stage: %v", err)
	}
	cfgSvc := &fakeBattleConfig{
		stage: &configv1.StageReply{Version: 1, ConfigJson: string(stageJSON)},
		growths: []*configv1.TowerLevelConfigInfo{
			{TowerId: 1, MaxLevel: 10, DamageGrowthBp: 1000},
		},
	}
	br := &fakeBroker{}
	svc := New(state.NewStore(newFakeBattleRedis()), r, cfgSvc,
		nil, &fakeTowerInventory{towers: []*inventoryv1.TowerInfo{{TowerId: 1, Level: 2}}},
		br, nil, idgen.NewSnowflake(1),
		config.BattleConfig{VerifyMode: "rule", VerifyEnabled: true, MinDurationSeconds: 1, MaxDurationSeconds: 3600},
		zap.NewNop())
	svc.cfgCache = cache.NewLocal(16, time.Minute)
	svc.growthCache = cache.NewLocal(16, time.Minute)
	svc.SetSocialClient(socialCli)
	return svc, br, cfgSvc
}

// settleState 把已开局战斗态的开始时间前移，满足最小战斗时长窗口。
func settleState(t *testing.T, svc *Service, battleID string) {
	t.Helper()
	st, err := svc.store.Get(context.Background(), battleID)
	if err != nil || st == nil {
		t.Fatalf("load battle state: st=%+v err=%v", st, err)
	}
	st.StartAt = time.Now().Unix() - 5
	if err := svc.store.Save(context.Background(), st, time.Minute); err != nil {
		t.Fatalf("save battle state: %v", err)
	}
}

// TestStartAssistResolveAndDegrade 验证助战解析成功合并塔等级、业务拒绝与依赖异常降级。
func TestStartAssistResolveAndDegrade(t *testing.T) {
	ctx := context.Background()

	// 允许助战：借用塔等级与自有等级取高值并截断到配置上限，返回有效配置体现成长
	social := &fakeSocialClient{reply: &socialv1.ResolveAssistReply{
		Allowed: true, Source: "friend", OwnerPlayerId: 2002,
		TowerLevels: map[int32]int32{1: 4, 2: 3},
	}}
	svc, _, _ := newStartTestService(t, social)
	reply, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1001, StageId: 1, AssistPlayerId: 2002})
	if err != nil {
		t.Fatalf("start with assist: %v", err)
	}
	if social.calls != 1 || social.last.GetPlayerId() != 1001 || social.last.GetOwnerPlayerId() != 2002 || social.last.GetStageId() != 1 {
		t.Fatalf("resolve assist request unexpected: %+v", social.last)
	}
	st, err := svc.store.Get(ctx, reply.GetBattleId())
	if err != nil || st == nil {
		t.Fatalf("load state: %v", err)
	}
	if st.AssistPlayerID != 2002 || st.AssistSource != "friend" || st.TowerLevels[1] != 4 || st.TowerLevels[2] != 3 {
		t.Fatalf("assist state unexpected: %+v", st)
	}
	var eff engine.Config
	if err := json.Unmarshal([]byte(reply.GetConfigJson()), &eff); err != nil {
		t.Fatalf("unmarshal effective config: %v", err)
	}
	// 塔 1 等级 4：steps=3，伤害 50*(10000+3*1000)/10000=65
	if len(eff.Towers) != 1 || eff.Towers[0].Damage != 65 {
		t.Fatalf("assist tower growth not applied: %+v", eff.Towers)
	}

	// 业务规则拒绝：直接失败并携带原因
	rejected := &fakeSocialClient{reply: &socialv1.ResolveAssistReply{Allowed: false, Reason: "not friend or guild member"}}
	svc, _, _ = newStartTestService(t, rejected)
	if _, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1001, StageId: 1, AssistPlayerId: 2002}); status.Code(err) != codes.FailedPrecondition ||
		status.Convert(err).Message() != "not friend or guild member" {
		t.Fatalf("assist rejected want FailedPrecondition with reason, got %v", err)
	}

	// social 不可用（Unavailable/其他错误/客户端为空）：降级为无加成，不阻断开局
	for _, cli := range []socialv1.SocialClient{
		&fakeSocialClient{err: status.Error(codes.Unavailable, "social down")},
		&fakeSocialClient{err: status.Error(codes.Internal, "unexpected")},
		nil,
	} {
		svc, _, _ = newStartTestService(t, cli)
		reply, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1001, StageId: 1, AssistPlayerId: 2002})
		if err != nil {
			t.Fatalf("assist degrade should still start: %v", err)
		}
		st, _ := svc.store.Get(ctx, reply.GetBattleId())
		if st.AssistPlayerID != 0 || st.AssistSource != "" || st.TowerLevels[1] != 2 || len(st.TowerLevels) != 1 {
			t.Fatalf("degraded state unexpected: %+v", st)
		}
	}

	// 未请求助战时不调用 social
	social = &fakeSocialClient{}
	svc, _, _ = newStartTestService(t, social)
	if _, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1001, StageId: 1}); err != nil {
		t.Fatalf("start without assist: %v", err)
	}
	if social.calls != 0 {
		t.Fatalf("social should not be called without assist_player_id: calls=%d", social.calls)
	}
}

// TestStartBossContextAndSettleEvent 验证 Boss 上下文写入战斗态并在 battle.settled 事件中回传。
func TestStartBossContextAndSettleEvent(t *testing.T) {
	ctx := context.Background()
	svc, br, _ := newStartTestService(t, nil)
	reply, err := svc.Start(ctx, &battlev1.StartRequest{
		PlayerId: 1001, StageId: 1, BossId: "boss-7", ChallengeId: "challenge-9",
	})
	if err != nil {
		t.Fatalf("start boss battle: %v", err)
	}
	st, err := svc.store.Get(ctx, reply.GetBattleId())
	if err != nil || st.BossID != "boss-7" || st.ChallengeID != "challenge-9" {
		t.Fatalf("boss context not stored: %+v err=%v", st, err)
	}
	settleState(t, svc, reply.GetBattleId())
	// 空操作 + 全零结果在规则校验下合法（失败局，比分 0）
	settled, err := svc.Settle(ctx, &battlev1.SettleRequest{
		BattleId: reply.GetBattleId(), PlayerId: 1001,
		ClaimedResult: &battlev1.Result{},
	})
	if err != nil || !settled.GetVerified() {
		t.Fatalf("settle boss battle unexpected: %+v err=%v", settled, err)
	}
	var settledEvt *event.BattleSettled
	for _, e := range br.events {
		if e.subject != event.SubjectBattleSettled {
			continue
		}
		var ev event.BattleSettled
		if err := json.Unmarshal(e.data, &ev); err != nil {
			t.Fatalf("unmarshal settled event: %v", err)
		}
		settledEvt = &ev
	}
	if settledEvt == nil || !settledEvt.Verified || settledEvt.BossID != "boss-7" || settledEvt.ChallengeID != "challenge-9" {
		t.Fatalf("battle.settled boss context unexpected: %+v", settledEvt)
	}
}
