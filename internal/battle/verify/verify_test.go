package verify

import (
	"testing"

	"ngame/engine"
)

// TestDecide 验证三种模式的决策：full 必重放、rule 必不重放、sample 稳定抽样。
func TestDecide(t *testing.T) {
	if d := Decide(ModeFull, "b1", 0); !d.Replay {
		t.Fatal("full mode must replay")
	}
	if d := Decide(ModeRule, "b1", 1); d.Replay {
		t.Fatal("rule mode must not replay")
	}
	if d := Decide(ModeSample, "b1", 1); !d.Replay {
		t.Fatal("sample rate 1 must replay")
	}
	if d := Decide(ModeSample, "b1", 0); d.Replay {
		t.Fatal("sample rate 0 must not replay")
	}
	// 同一 battle_id 结果必须稳定
	first := Decide(ModeSample, "battle-stable-id", 0.5).Replay
	for i := 0; i < 20; i++ {
		if Decide(ModeSample, "battle-stable-id", 0.5).Replay != first {
			t.Fatal("sampling must be deterministic for same battle id")
		}
	}
}

// TestRuleCheck 验证规则校验对合法结果的放行与典型作弊结果的拒绝。
func TestRuleCheck(t *testing.T) {
	cfg := engine.DefaultStage()
	actions := []engine.Action{{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1}}
	actual := engine.Run(12345, cfg, actions)

	if err := RuleCheck(cfg, actual, actions); err != nil {
		t.Fatalf("engine result should pass rule check: %v", err)
	}

	// 构造一个合法通关结果
	good := engine.Result{
		Won: true, Stars: 3, Killed: 15, Leaked: 0,
		BaseHP: cfg.BaseHP, Ticks: 300, Gold: cfg.StartGold,
	}
	if err := RuleCheck(cfg, good, actions); err != nil {
		t.Fatalf("good result should pass: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*engine.Result)
	}{
		{"stars out of range", func(r *engine.Result) { r.Stars = 4 }},
		{"base hp out of range", func(r *engine.Result) { r.BaseHP = cfg.BaseHP + 1 }},
		{"killed exceeds total", func(r *engine.Result) { r.Killed = 16 }},
		{"negative ticks", func(r *engine.Result) { r.Ticks = -1 }},
		{"ticks beyond max", func(r *engine.Result) { r.Ticks = cfg.MaxTick + 1 }},
		{"stars inconsistent with hp", func(r *engine.Result) { r.BaseHP = cfg.BaseHP / 2; r.Stars = 3 }},
		{"won not accounting enemies", func(r *engine.Result) { r.Killed = 14 }},
		{"lost with stars", func(r *engine.Result) { r.Won = false; r.Ticks = cfg.MaxTick }},
		{"lost ended early", func(r *engine.Result) { r.Won = false; r.Stars = 0; r.Ticks = 10 }},
		{"gold exceeds upper bound", func(r *engine.Result) { r.Gold = cfg.StartGold + 15*10 + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := good
			tc.mut(&r)
			if err := RuleCheck(cfg, r, actions); err == nil {
				t.Fatalf("expected reject for %s", tc.name)
			}
		})
	}
}

// TestRuleCheckStage2Mechanics 验证规则校验兼容分裂/波次奖励/提前召唤/技能与无尽模式。
func TestRuleCheckStage2Mechanics(t *testing.T) {
	cfg := engine.DefaultStage()
	cfg.EngineVersion = engine.EngineVersionMechanics
	cfg.Mode = engine.ModeChallenge
	cfg.Enemies = []engine.EnemyConfig{
		{ID: 1, HP: 100, Speed: 20 * engine.Scale, Reward: 10, Damage: 10, SplitEnemyID: 2, SplitCount: 2},
		{ID: 2, HP: 30, Speed: 20 * engine.Scale, Reward: 5, Damage: 5},
	}
	cfg.Waves = []engine.WaveConfig{
		{StartTick: 0, EnemyID: 1, Count: 2, IntervalTicks: 10, RewardGold: 50},
		{StartTick: 30, EnemyID: 1, Count: 1, IntervalTicks: 10, EarlyCallReward: 100, RewardGold: 20},
	}
	cfg.Skills = []engine.SkillConfig{
		{ID: 1, GoldCost: 10, CooldownTicks: 5, Damage: 50, Radius: 300 * engine.Scale, FreezeTicks: 2},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("stage2 cfg invalid: %v", err)
	}
	actions := []engine.Action{
		{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1},
		{Tick: 2, Type: engine.ActionBuild, SlotID: 1, Param: 1},
		{Tick: 5, Type: engine.ActionSkill, Param: 1, TargetX: 300 * engine.Scale, TargetY: 500 * engine.Scale},
		{Tick: 20, Type: engine.ActionCallWave, Param: 1},
	}
	honest := engine.Run(99, cfg, actions)
	if err := RuleCheck(cfg, honest, actions); err != nil {
		t.Fatalf("honest stage2 result should pass rule check: %+v err=%v", honest, err)
	}
	// 金币上界包含分裂子代奖励、波次奖励与提前召唤奖励
	tooRich := honest
	tooRich.Gold = honest.Gold + 10000
	if err := RuleCheck(cfg, tooRich, actions); err == nil {
		t.Fatal("gold above split/wave/early-call bound should be rejected")
	}
	// 击杀+漏怪不能超过分裂展开后的总数
	tooMany := honest
	tooMany.Killed = 1000
	if err := RuleCheck(cfg, tooMany, actions); err == nil {
		t.Fatal("resolved count above expanded total should be rejected")
	}
	// 胜利必须处理完所有基础敌人
	unresolved := honest
	unresolved.Won = true
	unresolved.Stars = 3
	unresolved.BaseHP = cfg.BaseHP
	unresolved.Killed = 0
	unresolved.Leaked = 0
	if err := RuleCheck(cfg, unresolved, actions); err == nil {
		t.Fatal("won result that resolved no enemies should be rejected")
	}
	// 技能操作非法参数同样在规则校验阶段被拒
	badActions := append([]engine.Action{}, actions...)
	badActions[2].Param = 0
	if err := RuleCheck(cfg, honest, badActions); err == nil {
		t.Fatal("skill action with id 0 should be rejected")
	}

	// 无尽模式：坚持到 MaxTick 即胜利
	endless := engine.DefaultStage()
	endless.EngineVersion = engine.EngineVersionMechanics
	endless.Mode = engine.ModeEndless
	endless.MaxTick = 80
	endless.BaseHP = 10000
	endless.Waves = nil
	endless.Towers[0].Damage = 500
	endless.Towers[0].IntervalTicks = 1
	endless.Towers[0].Range = 3000 * engine.Scale
	endless.Enemies[0].HP = 50
	endless.Enemies[0].Damage = 5
	if err := endless.Validate(); err != nil {
		t.Fatalf("endless cfg invalid: %v", err)
	}
	endlessActions := []engine.Action{{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1}}
	endlessRes := engine.Run(7, endless, endlessActions)
	if !endlessRes.Won || endlessRes.Ticks != endless.MaxTick {
		t.Fatalf("endless should win at max tick: %+v", endlessRes)
	}
	if err := RuleCheck(endless, endlessRes, endlessActions); err != nil {
		t.Fatalf("honest endless result should pass: %v", err)
	}
	shortEndless := endlessRes
	shortEndless.Ticks = endless.MaxTick - 1
	if err := RuleCheck(endless, shortEndless, endlessActions); err == nil {
		t.Fatal("endless win before max_tick should be rejected")
	}
	negGold := endlessRes
	negGold.Gold = -1
	if err := RuleCheck(endless, negGold, endlessActions); err == nil {
		t.Fatal("negative endless gold should be rejected")
	}
}
