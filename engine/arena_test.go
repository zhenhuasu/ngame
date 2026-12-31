package engine

import "testing"

// arenaTestConfig 构造一张最小竞技场地图：路径 2000 长，塔槽位在路径中间，
// 进攻方兵种可拆塔并攻击基地。
func arenaTestConfig() Config {
	cfg := Config{
		Version:       1,
		EngineVersion: EngineVersionMechanics,
		Mode:          ModeArena,
		StageID:       9001,
		TickMS:        100,
		MaxTick:       200,
		BaseHP:        60,
		StartGold:     100,
		Path: []Point{
			{X: 0, Y: 500 * Scale},
			{X: 2000 * Scale, Y: 500 * Scale},
		},
		Slots: []Point{
			{X: 1000 * Scale, Y: 500 * Scale},
		},
		Towers: []TowerConfig{
			{ID: 1, Cost: 100, Range: 300 * Scale, Damage: 10, IntervalTicks: 5, MaxLevel: 10},
		},
		Enemies: []EnemyConfig{
			{ID: 1, HP: 30, Speed: 50 * Scale, Damage: 30},
		},
		Skills: []SkillConfig{
			{ID: 1, Name: "陨石", GoldCost: 10, CooldownTicks: 20, Damage: 50, Radius: 300 * Scale, TargetMode: SkillTargetPoint},
			{ID: 2, Name: "箭雨", CooldownTicks: 30, Damage: 5},
		},
		Arena: &ArenaConfig{
			DefenderTowers: []ArenaTowerConfig{{SlotID: 0, TowerID: 1, Level: 2}},
			AttackerUnits: []ArenaUnitConfig{
				{EnemyID: 1, Cost: 20, CooldownTicks: 5, MaxAlive: 3, TowerDamage: 10, AttackIntervalTicks: 5, AttackRange: 300 * Scale},
			},
			AttackerSkills:  []int32{1},
			DefenderSkills:  []int32{2},
			TowerHPBase:     40,
			TowerHPPerLevel: 10,
		},
	}
	return cfg
}

// TestArenaValidate 验证竞技场配置合法与非法引用校验。
func TestArenaValidate(t *testing.T) {
	cfg := arenaTestConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid arena config rejected: %v", err)
	}
	bad := arenaTestConfig()
	bad.Arena.DefenderTowers[0].TowerID = 99
	if err := bad.Validate(); err == nil {
		t.Fatalf("unknown defender tower should be rejected")
	}
	bad = arenaTestConfig()
	bad.Arena.AttackerUnits[0].EnemyID = 99
	if err := bad.Validate(); err == nil {
		t.Fatalf("unknown attacker unit should be rejected")
	}
	bad = arenaTestConfig()
	bad.Arena.AttackerSkills = []int32{99}
	if err := bad.Validate(); err == nil {
		t.Fatalf("unknown skill should be rejected")
	}
}

// TestArenaDeterministicAndWin 验证竞技场双端确定性、技能可拆塔且可摧毁基地获胜。
func TestArenaDeterministicAndWin(t *testing.T) {
	cfg := arenaTestConfig()
	// 第 0 tick 部署一个单位并用技能直接摧毁防守塔；后续持续部署直到基地被摧毁。
	actions := []Action{
		{Tick: 0, Type: ActionSkill, Param: 1, TargetX: 1000 * Scale, TargetY: 500 * Scale},
		{Tick: 0, Type: ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 6, Type: ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 12, Type: ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 18, Type: ActionDeploy, Param: 1, SlotID: 0},
	}
	if err := ValidateActions(actions, cfg.MaxTick); err != nil {
		t.Fatalf("validate actions: %v", err)
	}
	r1 := Run(42, cfg, actions)
	r2 := Run(42, cfg, actions)
	if r1 != r2 {
		t.Fatalf("arena replay not deterministic: %+v vs %+v", r1, r2)
	}
	if !r1.Won || r1.Stars != 3 || r1.DefenseBaseHP != 0 || r1.DestroyedTowers != 1 {
		t.Fatalf("unexpected arena win result: %+v", r1)
	}
	if r1.BaseHP != r1.DefenseBaseHP {
		t.Fatalf("base_hp and defense_base_hp should match: %+v", r1)
	}
}

// TestArenaDefenderWinsOnTimeout 验证不部署任何单位时时间耗尽判防守方胜。
func TestArenaDefenderWinsOnTimeout(t *testing.T) {
	cfg := arenaTestConfig()
	r := Run(7, cfg, nil)
	if r.Won || r.Stars != 0 || r.Ticks != cfg.MaxTick || r.DefenseBaseHP != cfg.BaseHP {
		t.Fatalf("unexpected timeout result: %+v", r)
	}
}

// TestArenaInvalidActionsIgnored 验证非法部署（军费不足/未知兵种/冷却中）不会改变结果。
func TestArenaInvalidActionsIgnored(t *testing.T) {
	cfg := arenaTestConfig()
	// 未知兵种与超过军费的重复部署应被重放自然忽略。
	actions := []Action{
		{Tick: 0, Type: ActionDeploy, Param: 99, SlotID: 0},
		{Tick: 0, Type: ActionDeploy, Param: 1, SlotID: 5},
	}
	r := Run(1, cfg, actions)
	if r.Won || r.DestroyedTowers != 0 || r.Leaked != 0 {
		t.Fatalf("invalid deploy should be ignored: %+v", r)
	}
}
