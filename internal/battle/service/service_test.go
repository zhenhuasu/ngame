package service

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/engine"
	"ngame/pkg/cache"
	"ngame/pkg/config"
)

// fakeUnlockPlayer 模拟 player.CheckStageUnlock 的解锁结果或 RPC 错误。
type fakeUnlockPlayer struct {
	playerv1.PlayerClient
	unlocked bool
	err      error
	calls    int
}

func (f *fakeUnlockPlayer) CheckStageUnlock(_ context.Context, _ *playerv1.CheckStageUnlockRequest, _ ...grpc.CallOption) (*playerv1.CheckStageUnlockReply, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &playerv1.CheckStageUnlockReply{Unlocked: f.unlocked}, nil
}

// fakeTowerInventory 模拟 inventory.GetTowers。
type fakeTowerInventory struct {
	inventoryv1.InventoryClient
	towers []*inventoryv1.TowerInfo
	err    error
}

func (f *fakeTowerInventory) GetTowers(_ context.Context, _ *inventoryv1.GetTowersRequest, _ ...grpc.CallOption) (*inventoryv1.GetTowersReply, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &inventoryv1.GetTowersReply{Towers: f.towers}, nil
}

// fakeBattleConfig 提供塔成长配置，并为 Start 的关卡查询返回 NotFound。
type fakeBattleConfig struct {
	configv1.ConfigClient
	growths []*configv1.TowerLevelConfigInfo
	stage   *configv1.StageReply
	err     error
}

func (f *fakeBattleConfig) GetTowerLevels(_ context.Context, _ *configv1.GetTowerLevelsRequest, _ ...grpc.CallOption) (*configv1.GetTowerLevelsReply, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &configv1.GetTowerLevelsReply{Towers: f.growths}, nil
}

func (f *fakeBattleConfig) GetStage(_ context.Context, _ *configv1.GetStageRequest, _ ...grpc.CallOption) (*configv1.StageReply, error) {
	if f.stage == nil {
		return nil, status.Error(codes.NotFound, "stage not found")
	}
	return f.stage, nil
}

// newTestBattleService 构造只含缓存与日志的最小服务，用于测试解锁与有效配置逻辑。
func newTestBattleService(p *fakeUnlockPlayer, inv *fakeTowerInventory, cfg *fakeBattleConfig, strict bool) *Service {
	return &Service{
		player:      p,
		inventory:   inv,
		configCli:   cfg,
		cfg:         config.BattleConfig{StrictUnlock: strict},
		logger:      zap.NewNop(),
		cfgCache:    cache.NewLocal(16, time.Minute),
		growthCache: cache.NewLocal(16, 5*time.Minute),
	}
}

// TestStartUnlockChecks 验证解锁校验：未解锁拒绝、异常按 strict_unlock 决定降级放行或拒绝。
func TestStartUnlockChecks(t *testing.T) {
	ctx := context.Background()

	// 未解锁：无论 strict 与否都拒绝开局
	for _, strict := range []bool{false, true} {
		p := &fakeUnlockPlayer{unlocked: false}
		svc := newTestBattleService(p, nil, &fakeBattleConfig{}, strict)
		_, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1, StageId: 3})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("strict=%v locked stage: got err=%v, want FailedPrecondition", strict, err)
		}
	}

	// player 服务异常 + strict=false：降级放行（继续查关卡配置，得到 NotFound 而非解锁拒绝）
	p := &fakeUnlockPlayer{err: status.Error(codes.Unavailable, "player down")}
	svc := newTestBattleService(p, nil, &fakeBattleConfig{}, false)
	_, err := svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1, StageId: 1})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("fail-open degraded start should proceed to config: got err=%v, want NotFound", err)
	}

	// player 服务异常 + strict=true：拒绝开局，避免进度服务故障导致越级
	p = &fakeUnlockPlayer{err: status.Error(codes.Unavailable, "player down")}
	svc = newTestBattleService(p, nil, &fakeBattleConfig{}, true)
	_, err = svc.Start(ctx, &battlev1.StartRequest{PlayerId: 1, StageId: 1})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("strict unlock should reject on player error: got err=%v, want Unavailable", err)
	}
}

// TestLoadTowerLevelsAndEffectiveConfig 验证塔等级读取降级与有效配置按万分比成长缩放。
func TestLoadTowerLevelsAndEffectiveConfig(t *testing.T) {
	ctx := context.Background()

	// inventory 异常：降级为空等级，不影响开局
	svc := newTestBattleService(nil, &fakeTowerInventory{err: status.Error(codes.Unavailable, "down")}, &fakeBattleConfig{}, false)
	if levels := svc.loadTowerLevels(ctx, 1); len(levels) != 0 {
		t.Fatalf("inventory error should degrade to empty levels: %+v", levels)
	}

	inv := &fakeTowerInventory{towers: []*inventoryv1.TowerInfo{
		{TowerId: 1, Level: 3}, {TowerId: 2, Level: 1}, {TowerId: 0, Level: 5},
	}}
	cfg := &fakeBattleConfig{growths: []*configv1.TowerLevelConfigInfo{
		{TowerId: 1, MaxLevel: 5, DamageGrowthBp: 2000, RangeGrowthBp: 500, IntervalReductionTicks: 1},
	}}
	svc = newTestBattleService(nil, inv, cfg, false)
	levels := svc.loadTowerLevels(ctx, 1)
	if len(levels) != 2 || levels[1] != 3 || levels[2] != 1 {
		t.Fatalf("unexpected tower levels: %+v", levels)
	}

	base := engine.DefaultStage()
	base.Towers = []engine.TowerConfig{{ID: 1, Damage: 50, Range: 100, IntervalTicks: 10}}
	effective := svc.buildEffectiveConfig(ctx, base, levels)
	if len(effective.Towers) != 1 {
		t.Fatalf("effective towers = %+v", effective.Towers)
	}
	got := effective.Towers[0]
	// level=3 => steps=2 => damage 50 * (10000+2*2000)/10000 = 70
	// range 100 * (10000+2*500)/10000 = 110，interval 10 - 2*1 = 8
	if got.Damage != 70 || got.Range != 110 || got.IntervalTicks != 8 {
		t.Fatalf("unexpected effective tower stats: %+v", got)
	}
	// 不应污染基础配置（共享缓存对象）
	if base.Towers[0].Damage != 50 || base.Towers[0].Range != 100 || base.Towers[0].IntervalTicks != 10 {
		t.Fatalf("base config mutated: %+v", base.Towers[0])
	}

	// 无塔等级时直接返回基础配置
	plain := svc.buildEffectiveConfig(ctx, base, nil)
	if plain.Towers[0].Damage != 50 {
		t.Fatalf("empty levels should keep base stats: %+v", plain.Towers[0])
	}

	// 阶段二字段（引擎版本、技能、多路径等）必须随有效配置原样保留
	phase2 := engine.DefaultStage()
	phase2.EngineVersion = engine.EngineVersionMechanics
	phase2.Mode = engine.ModeChallenge
	phase2.Paths = [][]engine.Point{phase2.Path, phase2.Path}
	phase2.Skills = []engine.SkillConfig{{ID: 1, Damage: 100, Radius: 500 * engine.Scale}}
	phase2.Towers[0].AttackMode = engine.AttackModeAOE
	phase2.Towers[0].SplashRadius = 100 * engine.Scale
	eff2 := engine.ApplyTowerLevels(phase2, []engine.TowerGrowth{{TowerID: 1, DamageGrowthBP: 2000}}, map[int32]int32{1: 2})
	if eff2.EngineVersion != engine.EngineVersionMechanics || eff2.Mode != engine.ModeChallenge ||
		len(eff2.Paths) != 2 || len(eff2.Skills) != 1 ||
		eff2.Towers[0].AttackMode != engine.AttackModeAOE || eff2.Towers[0].SplashRadius != 100*engine.Scale {
		t.Fatalf("effective config lost phase2 fields: %+v", eff2)
	}
}

// TestResolveEngineVersion 验证结算引擎版本的快照优先、旧战斗态回退与版本上限校验。
func TestResolveEngineVersion(t *testing.T) {
	cases := []struct {
		name         string
		stateVersion int32
		configVer    int32
		want         int32
		wantErr      bool
	}{
		{"snapshot wins", engine.EngineVersionMechanics, engine.EngineVersionLegacy, engine.EngineVersionMechanics, false},
		{"legacy snapshot zero falls back to config", 0, engine.EngineVersionMechanics, engine.EngineVersionMechanics, false},
		{"legacy snapshot zero and config zero normalize 1", 0, 0, engine.EngineVersionLegacy, false},
		{"negative snapshot falls back", -1, engine.EngineVersionMechanics, engine.EngineVersionMechanics, false},
		{"unsupported snapshot rejects", engine.CurrentEngineVersion + 1, engine.EngineVersionLegacy, 0, true},
		{"unsupported config rejects", 0, engine.CurrentEngineVersion + 1, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEngineVersion(tc.stateVersion, tc.configVer)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got version %d", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got version=%d err=%v, want %d", got, err, tc.want)
			}
		})
	}
}
