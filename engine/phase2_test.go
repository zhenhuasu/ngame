package engine

import "testing"

// phase2BaseStage 返回阶段二测试用的基础关卡：单路径 1000 逻辑单位，塔位在路径中点。
func phase2BaseStage() Config {
	return Config{
		Version:       1,
		EngineVersion: EngineVersionMechanics,
		Mode:          ModeNormal,
		TickMS:        100,
		MaxTick:       500,
		BaseHP:        1000,
		StartGold:     500,
		Path:          []Point{{X: 0, Y: 0}, {X: 1000 * Scale, Y: 0}},
		Slots:         []Point{{X: 500 * Scale, Y: 0}},
		Towers: []TowerConfig{
			{ID: 1, Cost: 0, Range: 600 * Scale, Damage: 10, IntervalTicks: 10, UpgradeCost: 0, MaxLevel: 3},
		},
		Enemies: []EnemyConfig{
			{ID: 1, HP: 100, Speed: 10 * Scale, Reward: 10, Damage: 10},
		},
		Waves: []WaveConfig{
			{StartTick: 0, EnemyID: 1, Count: 1, IntervalTicks: 10},
		},
	}
}

type enemySpec struct {
	ec      EnemyConfig
	dist    int64
	pathIdx int32
}

// newCombatSim 构造带一座已建造塔的模拟，并按给定路径进度放置敌人。
func newCombatSim(tc TowerConfig, specs ...enemySpec) (*Simulation, []*Enemy) {
	cfg := phase2BaseStage()
	if tc.ID == 0 {
		tc.ID = 1
	}
	if tc.Range == 0 {
		tc.Range = 600 * Scale
	}
	if tc.IntervalTicks == 0 {
		tc.IntervalTicks = 10
	}
	if tc.MaxLevel == 0 {
		tc.MaxLevel = 3
	}
	cfg.Towers = []TowerConfig{tc}
	s := New(1, cfg)
	s.towers = append(s.towers, &Tower{
		ID: 1, SlotID: 0, ConfigID: tc.ID, Level: 1,
		X: cfg.Slots[0].X, Y: cfg.Slots[0].Y, Alive: true,
	})
	out := make([]*Enemy, 0, len(specs))
	for _, sp := range specs {
		ec := sp.ec
		if ec.ID == 0 {
			ec.ID = 1
		}
		if ec.Speed == 0 {
			ec.Speed = 10 * Scale
		}
		if ec.HP == 0 {
			ec.HP = 500
		}
		e := s.newEnemy(ec, sp.pathIdx, sp.dist, -1, 0, 0, 0, 0)
		s.enemies = append(s.enemies, e)
		out = append(out, e)
	}
	return s, out
}

// TestLegacyGoldenReplay 锁定阶段一旧配置在引擎扩展后的回放结果不变。
func TestLegacyGoldenReplay(t *testing.T) {
	cfg := DefaultStage()
	wantWithActions := Result{Won: true, Stars: 3, Killed: 15, Leaked: 0, BaseHP: 1000, Ticks: 252, Gold: 400}
	wantNoActions := Result{Won: true, Stars: 2, Killed: 0, Leaked: 15, BaseHP: 850, Ticks: 494, Gold: 500}
	for _, seed := range []uint64{1, 7, 42, 123} {
		if got := Run(seed, cfg, sampleActions()); got != wantWithActions {
			t.Fatalf("seed=%d actions legacy golden changed: got %+v want %+v", seed, got, wantWithActions)
		}
		if got := Run(seed, cfg, nil); got != wantNoActions {
			t.Fatalf("seed=%d nil-actions legacy golden changed: got %+v want %+v", seed, got, wantNoActions)
		}
	}
	// 引擎版本字段不影响零值配置的回放结果
	for _, ver := range []int32{0, EngineVersionLegacy, EngineVersionMechanics} {
		c := cfg
		c.EngineVersion = ver
		if got := Run(42, c, sampleActions()); got != wantWithActions {
			t.Fatalf("engine_version=%d changed legacy replay: %+v", ver, got)
		}
	}
}

// TestValidateStage2Mechanics 校验阶段二新增字段的合法性检查。
func TestValidateStage2Mechanics(t *testing.T) {
	base := phase2BaseStage()
	if err := base.Validate(); err != nil {
		t.Fatalf("valid phase2 stage rejected: %v", err)
	}
	legacy := DefaultStage()
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy stage rejected: %v", err)
	}
	bad := []struct {
		name string
		mut  func(*Config)
	}{
		{"unsupported damage type", func(c *Config) { c.Towers[0].DamageType = "fire" }},
		{"unsupported attack mode", func(c *Config) { c.Towers[0].AttackMode = "laser" }},
		{"crit out of range", func(c *Config) { c.Towers[0].CritChanceBP = 10001 }},
		{"slow out of range", func(c *Config) { c.Towers[0].SlowPercent = 101 }},
		{"negative splash", func(c *Config) { c.Towers[0].SplashRadius = -1 }},
		{"unsupported engine version", func(c *Config) { c.EngineVersion = CurrentEngineVersion + 1 }},
		{"unsupported mode", func(c *Config) { c.Mode = "pvp" }},
		{"empty path", func(c *Config) { c.Path = nil; c.Paths = nil }},
		{"short extra path", func(c *Config) { c.Paths = [][]Point{{{X: 0}, {X: 1}}, {{X: 0}}} }},
		{"wave path out of range", func(c *Config) { c.Waves[0].PathIndex = 1 }},
		{"unknown split enemy", func(c *Config) {
			c.Enemies[0].SplitEnemyID = 99
			c.Enemies[0].SplitCount = 1
		}},
		{"split without count", func(c *Config) { c.Enemies[0].SplitEnemyID = 1 }},
		{"split cycle", func(c *Config) {
			c.Enemies[0].SplitEnemyID = 1
			c.Enemies[0].SplitCount = 1
		}},
		{"split tree too deep", func(c *Config) {
			c.Enemies = nil
			for i := int32(1); i <= 11; i++ {
				e := EnemyConfig{ID: i, HP: 10, Speed: 10 * Scale}
				if i < 11 {
					e.SplitEnemyID = i + 1
					e.SplitCount = 1
				}
				c.Enemies = append(c.Enemies, e)
			}
			c.Waves = []WaveConfig{{EnemyID: 1, Count: 1}}
		}},
		{"split tree too large", func(c *Config) {
			c.Enemies = []EnemyConfig{
				{ID: 1, HP: 10, Speed: 10 * Scale, SplitEnemyID: 2, SplitCount: 100},
				{ID: 2, HP: 10, Speed: 10 * Scale, SplitEnemyID: 3, SplitCount: 100},
				{ID: 3, HP: 10, Speed: 10 * Scale},
			}
			c.Waves = []WaveConfig{{EnemyID: 1, Count: 1}}
		}},
		{"duplicate skill", func(c *Config) {
			c.Skills = []SkillConfig{{ID: 1}, {ID: 1}}
		}},
		{"invalid skill target", func(c *Config) { c.Skills = []SkillConfig{{ID: 1, TargetMode: "world"}} }},
		{"negative skill cost", func(c *Config) { c.Skills = []SkillConfig{{ID: 1, GoldCost: -1}} }},
		{"endless without enemies", func(c *Config) {
			c.Mode = ModeEndless
			c.Enemies = nil
			c.Waves = nil
		}},
		{"endless negative param", func(c *Config) {
			c.Mode = ModeEndless
			c.Waves = nil
			c.EndlessWaveIntervalTicks = -1
		}},
	}
	for _, tc := range bad {
		cfg := phase2BaseStage()
		tc.mut(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
	// 无尽模式允许不配置静态 Waves
	endless := phase2BaseStage()
	endless.Mode = ModeEndless
	endless.Waves = nil
	if err := endless.Validate(); err != nil {
		t.Fatalf("endless stage without static waves should validate: %v", err)
	}
	// 合法的两段分裂链
	chain := phase2BaseStage()
	chain.Enemies = []EnemyConfig{
		{ID: 1, HP: 100, Speed: 10 * Scale, SplitEnemyID: 2, SplitCount: 2},
		{ID: 2, HP: 20, Speed: 10 * Scale},
	}
	chain.Waves = []WaveConfig{{EnemyID: 1, Count: 1}}
	if err := chain.Validate(); err != nil {
		t.Fatalf("valid split chain rejected: %v", err)
	}
}

// TestDamageTypesArmorShield 验证伤害类型、抗性减伤与护盾吸收顺序。
func TestDamageTypesArmorShield(t *testing.T) {
	ec := EnemyConfig{ID: 1, HP: 1000, Speed: 10 * Scale, Armor: 10000, MagicResist: 10000, Shield: 20}
	cases := []struct {
		name     string
		dmgType  string
		wantHP   int64
		wantShld int64
	}{
		{"physical", DamageTypePhysical, 970, 0}, // 100 -> 减伤 50 -> 护盾 20 -> 扣血 30
		{"empty defaults physical", "", 970, 0},
		{"magic", DamageTypeMagic, 970, 0},
		{"true ignores resist", DamageTypeTrue, 920, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, es := newCombatSim(TowerConfig{ID: 1, Damage: 100, DamageType: tc.dmgType}, enemySpec{ec: ec, dist: 600 * Scale})
			s.towerAttack()
			if es[0].HP != tc.wantHP || es[0].Shield != tc.wantShld {
				t.Fatalf("got hp=%d shield=%d, want hp=%d shield=%d", es[0].HP, es[0].Shield, tc.wantHP, tc.wantShld)
			}
		})
	}
	// 抗性再高也至少造成 1 点伤害；护盾足以完全吸收时生命不变
	s, es := newCombatSim(TowerConfig{ID: 1, Damage: 1}, enemySpec{
		ec:   EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale, Armor: 9_000_000},
		dist: 600 * Scale,
	})
	s.towerAttack()
	if es[0].HP != 99 {
		t.Fatalf("minimum damage should be 1, hp=%d", es[0].HP)
	}
	s, es = newCombatSim(TowerConfig{ID: 1, Damage: 10}, enemySpec{
		ec:   EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale, Shield: 100},
		dist: 600 * Scale,
	})
	s.towerAttack()
	if es[0].HP != 100 || es[0].Shield != 90 {
		t.Fatalf("shield should absorb all damage: hp=%d shield=%d", es[0].HP, es[0].Shield)
	}
}

// TestFlyingAndCritDeterministic 验证对空限制与确定性暴击。
func TestFlyingAndCritDeterministic(t *testing.T) {
	flying := EnemyConfig{ID: 1, HP: 500, Speed: 10 * Scale, Flying: true}
	s, es := newCombatSim(TowerConfig{ID: 1, Damage: 50}, enemySpec{ec: flying, dist: 600 * Scale})
	s.towerAttack()
	if es[0].HP != 500 {
		t.Fatalf("ground-only tower should not hit flying enemy: hp=%d", es[0].HP)
	}
	s, es = newCombatSim(TowerConfig{ID: 1, Damage: 50, CanTargetAir: true}, enemySpec{ec: flying, dist: 600 * Scale})
	s.towerAttack()
	if es[0].HP != 450 {
		t.Fatalf("anti-air tower should hit flying enemy: hp=%d", es[0].HP)
	}

	// 100% 暴击，默认倍率 150%，显式倍率 200%
	s, es = newCombatSim(TowerConfig{ID: 1, Damage: 50, CritChanceBP: 10000}, enemySpec{ec: EnemyConfig{ID: 1, HP: 500}, dist: 600 * Scale})
	s.towerAttack()
	if es[0].HP != 425 {
		t.Fatalf("default crit multiplier should be 1.5x: hp=%d", es[0].HP)
	}
	runCrit := func(seed uint64) int64 {
		cfg := phase2BaseStage()
		cfg.Towers[0].Damage = 100
		cfg.Towers[0].CritChanceBP = 5000
		cfg.Towers[0].CritMultiplierBP = 20000
		cfg.Waves = []WaveConfig{{StartTick: 0, EnemyID: 1, Count: 5, IntervalTicks: 5}}
		return Run(seed, cfg, []Action{{Tick: 0, Type: ActionBuild, SlotID: 0, Param: 1}}).Gold
	}
	for _, seed := range []uint64{1, 7, 99} {
		first := runCrit(seed)
		for i := 0; i < 10; i++ {
			if got := runCrit(seed); got != first {
				t.Fatalf("crit replay with seed=%d not deterministic: %d != %d", seed, got, first)
			}
		}
	}
}

// TestRangeBoundary 验证射程边界：距离恰好等于 Range 可命中，超出 1 个定点单位不可命中。
func TestRangeBoundary(t *testing.T) {
	tc := TowerConfig{ID: 1, Range: 100 * Scale, Damage: 10, IntervalTicks: 10, MaxLevel: 1}
	ec := EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale}
	s, es := newCombatSim(tc, enemySpec{ec: ec, dist: 600 * Scale}) // 距塔 (500,0) 恰好 100
	s.towerAttack()
	if es[0].HP != 90 {
		t.Fatalf("enemy exactly on range boundary should be hit: hp=%d", es[0].HP)
	}
	s, es = newCombatSim(tc, enemySpec{ec: ec, dist: 601 * Scale}) // 距塔 101，超出射程
	s.towerAttack()
	if es[0].HP != 100 {
		t.Fatalf("enemy outside range should not be hit: hp=%d", es[0].HP)
	}
}

// TestAttackModesAOEChainPierce 验证范围、连锁与穿透的命中集合、上限与排序。
func TestAttackModesAOEChainPierce(t *testing.T) {
	ec := func() EnemyConfig { return EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale} }

	t.Run("aoe radius and max targets", func(t *testing.T) {
		tc := TowerConfig{ID: 1, Damage: 10, AttackMode: AttackModeAOE, SplashRadius: 100 * Scale, MaxTargets: 2}
		s, es := newCombatSim(tc,
			enemySpec{ec: ec(), dist: 800 * Scale}, // 主目标
			enemySpec{ec: ec(), dist: 750 * Scale}, // 距主目标 50，命中
			enemySpec{ec: ec(), dist: 700 * Scale}, // 距主目标 100，命中但受 MaxTargets=2 限制
			enemySpec{ec: ec(), dist: 600 * Scale}, // 距主目标 200，超半径
		)
		s.towerAttack()
		if es[0].HP != 90 || es[1].HP != 90 {
			t.Fatalf("primary and nearest splash target should be hit: %d %d", es[0].HP, es[1].HP)
		}
		if es[2].HP != 100 || es[3].HP != 100 {
			t.Fatalf("capped/out-of-radius targets should not be hit: %d %d", es[2].HP, es[3].HP)
		}
		// 边界：距离恰好等于 SplashRadius 时命中
		tc.MaxTargets = 0
		s, es = newCombatSim(tc,
			enemySpec{ec: ec(), dist: 800 * Scale},
			enemySpec{ec: ec(), dist: 700 * Scale},
		)
		s.towerAttack()
		if es[1].HP != 90 {
			t.Fatalf("exact splash boundary should be hit: hp=%d", es[1].HP)
		}
	})

	t.Run("chain jumps nearest without repeat", func(t *testing.T) {
		tc := TowerConfig{ID: 1, Damage: 10, AttackMode: AttackModeChain, SplashRadius: 50 * Scale, ChainCount: 2}
		s, es := newCombatSim(tc,
			enemySpec{ec: ec(), dist: 900 * Scale}, // 主目标
			enemySpec{ec: ec(), dist: 880 * Scale}, // 距主目标 20，第一跳
			enemySpec{ec: ec(), dist: 860 * Scale}, // 距第一跳 20，但超过 ChainCount
		)
		s.towerAttack()
		if es[0].HP != 90 || es[1].HP != 90 || es[2].HP != 100 {
			t.Fatalf("chain count 2 should hit primary + nearest only: %d %d %d", es[0].HP, es[1].HP, es[2].HP)
		}
		// ChainCount 足够大时每个敌人只命中一次（不重复扣血）
		tc.ChainCount = 10
		s, es = newCombatSim(tc,
			enemySpec{ec: ec(), dist: 900 * Scale},
			enemySpec{ec: ec(), dist: 880 * Scale},
			enemySpec{ec: ec(), dist: 860 * Scale},
		)
		s.towerAttack()
		for i, e := range es {
			if e.HP != 90 {
				t.Fatalf("chain target %d should be hit exactly once: hp=%d", i, e.HP)
			}
		}
	})

	t.Run("pierce corridor", func(t *testing.T) {
		tc := TowerConfig{ID: 1, Range: 600 * Scale, Damage: 10, AttackMode: AttackModePierce, SplashRadius: 50 * Scale, MaxTargets: 2}
		s, es := newCombatSim(tc,
			enemySpec{ec: ec(), dist: 800 * Scale}, // 主目标，射线正前方
			enemySpec{ec: ec(), dist: 650 * Scale}, // 射线走廊内（y=0）
			enemySpec{ec: ec(), dist: 600 * Scale}, // 走廊内但 MaxTargets=2 限制
			enemySpec{ec: ec(), dist: 0, pathIdx: 0},
		)
		// 手动构造一个侧偏敌人：从新模拟中替换第三个敌人位置（同路径无法偏 y，改用第二条路径验证）
		cfg := phase2BaseStage()
		cfg.Paths = [][]Point{
			{{X: 0, Y: 0}, {X: 1000 * Scale, Y: 0}},
			{{X: 0, Y: 200 * Scale}, {X: 1000 * Scale, Y: 200 * Scale}},
		}
		cfg.Towers = []TowerConfig{tc}
		s = New(1, cfg)
		s.towers = append(s.towers, &Tower{ID: 1, SlotID: 0, ConfigID: 1, Level: 1, X: 500 * Scale, Y: 0, Alive: true})
		primary := s.newEnemy(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale}, 0, 800*Scale, -1, 0, 0, 0, 0)
		corridor := s.newEnemy(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale}, 0, 650*Scale, -1, 0, 0, 0, 0)
		side := s.newEnemy(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale}, 1, 600*Scale, -1, 0, 0, 0, 0)
		behind := s.newEnemy(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale}, 0, 300*Scale, -1, 0, 0, 0, 0)
		s.enemies = append(s.enemies, primary, corridor, side, behind)
		s.towerAttack()
		if primary.HP != 90 || corridor.HP != 90 {
			t.Fatalf("pierce should hit primary and corridor target: %d %d", primary.HP, corridor.HP)
		}
		if side.HP != 100 || behind.HP != 100 {
			t.Fatalf("side/behind enemies should not be hit: %d %d", side.HP, behind.HP)
		}
		_ = es
	})
}

// TestSlowStunEnrageHeal 验证减速/眩晕/免疫/狂暴/回复的确定性移动结算。
func TestSlowStunEnrageHeal(t *testing.T) {
	newMoveSim := func(ec EnemyConfig) (*Simulation, *Enemy) {
		cfg := phase2BaseStage()
		// 塔不参与本测试
		cfg.Towers = nil
		s := New(1, cfg)
		if ec.ID == 0 {
			ec.ID = 1
		}
		if ec.HP == 0 {
			ec.HP = 100
		}
		e := s.newEnemy(ec, 0, 0, -1, 0, 0, 0, 0)
		s.enemies = append(s.enemies, e)
		return s, e
	}

	s, e := newMoveSim(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale})
	tc := TowerConfig{SlowPercent: 50, SlowTicks: 3}
	s.applyTowerHit(e, tc, 0)
	for i := 0; i < 4; i++ {
		s.moveEnemies()
	}
	// 前 3 tick 速度 5，第 4 tick 恢复 10
	if e.Dist != (5+5+5+10)*Scale {
		t.Fatalf("slow movement mismatch: dist=%d want=%d", e.Dist, 25*Scale)
	}
	// 更强减速覆盖，较弱减速不覆盖
	s.applyTowerHit(e, TowerConfig{SlowPercent: 30, SlowTicks: 5}, 0)
	s.applyTowerHit(e, TowerConfig{SlowPercent: 50, SlowTicks: 2}, 0)
	s.applyTowerHit(e, TowerConfig{SlowPercent: 30, SlowTicks: 5}, 0)
	if e.SlowPercent != 50 || e.SlowRemaining != 2 {
		t.Fatalf("strongest slow should win: percent=%d remaining=%d", e.SlowPercent, e.SlowRemaining)
	}

	// 免疫减速的敌人不会被减速或冰冻，但眩晕仍生效
	s, e = newMoveSim(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale, ImmuneToSlow: true})
	s.applyTowerHit(e, TowerConfig{SlowPercent: 50, SlowTicks: 3, StunTicks: 2}, 0)
	if e.SlowRemaining != 0 || e.StunRemaining != 2 {
		t.Fatalf("immune enemy control mismatch: slow=%d stun=%d", e.SlowRemaining, e.StunRemaining)
	}
	s.moveEnemies()
	s.moveEnemies()
	if e.Dist != 0 {
		t.Fatalf("stunned enemy should not move for 2 ticks: dist=%d", e.Dist)
	}
	s.moveEnemies()
	if e.Dist != 10*Scale {
		t.Fatalf("enemy should resume after stun: dist=%d", e.Dist)
	}

	// 狂暴：生命首次降到阈值以下后速度提升 50%，同 tick 即生效
	s, e = newMoveSim(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale, EnragePercent: 30})
	e.HP = 30
	s.moveEnemies()
	if !e.Enraged || e.Dist != 15*Scale {
		t.Fatalf("enrage should boost speed by 50%%: enraged=%v dist=%d", e.Enraged, e.Dist)
	}

	// 每 tick 回复不超过最大生命
	s, e = newMoveSim(EnemyConfig{ID: 1, HP: 100, Speed: 10 * Scale, HealPerTick: 30})
	e.HP = 50
	s.moveEnemies()
	if e.HP != 80 {
		t.Fatalf("heal per tick mismatch: hp=%d", e.HP)
	}
	s.moveEnemies()
	if e.HP != 100 {
		t.Fatalf("heal should clamp to max hp: hp=%d", e.HP)
	}
}

// TestSplitEnemyAndWaveReward 验证死亡分裂计数/奖励与波次完成奖励只发一次。
func TestSplitEnemyAndWaveReward(t *testing.T) {
	cfg := phase2BaseStage()
	cfg.Towers = nil
	cfg.Enemies = []EnemyConfig{
		{ID: 1, HP: 10, Speed: 10 * Scale, Reward: 10, SplitEnemyID: 2, SplitCount: 2},
		{ID: 2, HP: 5, Speed: 10 * Scale, Reward: 3},
	}
	cfg.Waves = []WaveConfig{{StartTick: 0, EnemyID: 1, Count: 1, IntervalTicks: 1, RewardGold: 100}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("split stage invalid: %v", err)
	}
	s := New(1, cfg)
	s.spawnWaves()
	if len(s.enemies) != 1 {
		t.Fatalf("expected 1 spawned enemy, got %d", len(s.enemies))
	}
	parent := s.enemies[0]
	s.killEnemy(parent)
	if s.killed != 1 || s.gold != cfg.StartGold+10 {
		t.Fatalf("parent kill accounting mismatch: killed=%d gold=%d", s.killed, s.gold)
	}
	children := 0
	for _, e := range s.enemies {
		if e.Alive {
			children++
			if e.ConfigID != 2 || e.Dist != 0 || e.PathIdx != 0 {
				t.Fatalf("unexpected split child: %+v", e)
			}
		}
	}
	if children != 2 {
		t.Fatalf("expected 2 split children, got %d", children)
	}
	if s.gold != cfg.StartGold+10 {
		t.Fatalf("wave reward should wait for children: gold=%d", s.gold)
	}
	var alive []*Enemy
	for _, e := range s.enemies {
		if e.Alive {
			alive = append(alive, e)
		}
	}
	s.killEnemy(alive[0])
	if s.gold != cfg.StartGold+13 {
		t.Fatalf("first child reward mismatch: gold=%d", s.gold)
	}
	s.killEnemy(alive[1])
	if s.gold != cfg.StartGold+16+100 {
		t.Fatalf("wave reward should be granted once after all resolved: gold=%d", s.gold)
	}
	if s.killed != 3 {
		t.Fatalf("expected 3 kills, got %d", s.killed)
	}
}

// TestSkillCastCooldownFreezeAndHeal 验证技能扣费/冷却/范围伤害/冰冻/基地修复与分裂快照。
func TestSkillCastCooldownFreezeAndHeal(t *testing.T) {
	cfg := phase2BaseStage()
	cfg.BaseHP = 1000
	cfg.StartGold = 200
	cfg.Skills = []SkillConfig{
		{ID: 1, GoldCost: 50, CooldownTicks: 5, Damage: 80, Radius: 100 * Scale, FreezeTicks: 2, TargetMode: SkillTargetPoint},
		{ID: 2, GoldCost: 0, BaseHeal: 200, TargetMode: SkillTargetSelf},
		{ID: 3, GoldCost: 10, Damage: 20, FreezeTicks: 2, TargetMode: SkillTargetSlot, Radius: 50 * Scale},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("skill stage invalid: %v", err)
	}
	s := New(1, cfg)
	s.gold = 200
	s.baseHP = 500
	a := s.newEnemy(EnemyConfig{ID: 1, HP: 200, Speed: 10 * Scale}, 0, 500*Scale, -1, 0, 0, 0, 0)
	b := s.newEnemy(EnemyConfig{ID: 1, HP: 200, Speed: 10 * Scale}, 0, 550*Scale, -1, 0, 0, 0, 0)
	c := s.newEnemy(EnemyConfig{ID: 1, HP: 200, Speed: 10 * Scale}, 0, 750*Scale, -1, 0, 0, 0, 0)
	s.enemies = append(s.enemies, a, b, c)

	cast := Action{Tick: 0, Type: ActionSkill, Param: 1, TargetX: 500 * Scale, TargetY: 0}
	s.applySkill(cast)
	if s.gold != 150 || a.HP != 120 || b.HP != 120 || c.HP != 200 {
		t.Fatalf("point skill result mismatch: gold=%d hp=%d/%d/%d", s.gold, a.HP, b.HP, c.HP)
	}
	if a.FreezeRemain != 2 || b.FreezeRemain != 2 || c.FreezeRemain != 0 {
		t.Fatalf("freeze should apply only to hit targets: %d/%d/%d", a.FreezeRemain, b.FreezeRemain, c.FreezeRemain)
	}
	// 同 tick 再次释放被冷却拦截，不扣费不再伤害
	s.applySkill(cast)
	if s.gold != 150 || a.HP != 120 {
		t.Fatalf("cooldown should block recast: gold=%d hp=%d", s.gold, a.HP)
	}
	// 冻结期间敌人不移动
	distBefore := a.Dist
	s.moveEnemies()
	if a.Dist != distBefore {
		t.Fatalf("frozen enemy should not move: dist=%d", a.Dist)
	}
	// 冷却结束且金币足够后可再次释放
	s.tick = 5
	s.gold = 100
	s.applySkill(cast)
	if s.gold != 50 || a.HP != 40 || b.HP != 40 || c.HP != 200 {
		t.Fatalf("second cast mismatch: gold=%d hp=%d/%d/%d", s.gold, a.HP, b.HP, c.HP)
	}
	// 金币不足：不扣费不生效
	s.tick = 10
	s.gold = 10
	s.applySkill(cast)
	if s.gold != 10 || a.HP != 40 {
		t.Fatalf("insufficient gold should skip cast: gold=%d hp=%d", s.gold, a.HP)
	}

	// 自施法修复基地并封顶
	s.applySkill(Action{Tick: 0, Type: ActionSkill, Param: 2})
	if s.baseHP != 700 {
		t.Fatalf("base heal mismatch: %d", s.baseHP)
	}
	s.applySkill(Action{Tick: 0, Type: ActionSkill, Param: 2})
	s.applySkill(Action{Tick: 0, Type: ActionSkill, Param: 2})
	if s.baseHP != 1000 {
		t.Fatalf("base heal should clamp to max: %d", s.baseHP)
	}

	// 槽位目标：槽位 0 位于 x=500*Scale，命中范围内 A/B，不命中 C；越界槽位不扣费
	s.gold = 100
	a.HP, b.HP, c.HP = 200, 200, 200
	s.applySkill(Action{Tick: 0, Type: ActionSkill, Param: 3, SlotID: 0})
	if s.gold != 90 || a.HP != 180 || b.HP != 180 || c.HP != 200 {
		t.Fatalf("slot skill mismatch: gold=%d hp=%d/%d/%d", s.gold, a.HP, b.HP, c.HP)
	}
	s.tick = 100
	goldBefore := s.gold
	s.applySkill(Action{Tick: 100, Type: ActionSkill, Param: 3, SlotID: 99})
	if s.gold != goldBefore {
		t.Fatalf("invalid slot should not deduct gold: gold=%d", s.gold)
	}

	// 免疫减速的敌人不受冰冻，但仍受技能伤害
	immune := s.newEnemy(EnemyConfig{ID: 1, HP: 200, Speed: 10 * Scale, ImmuneToSlow: true}, 0, 520*Scale, -1, 0, 0, 0, 0)
	s.enemies = []*Enemy{immune}
	s.skillReady[0] = 0
	s.gold = 100
	s.applySkill(cast)
	if immune.HP != 120 || immune.FreezeRemain != 0 {
		t.Fatalf("immune enemy should take damage but not freeze: hp=%d freeze=%d", immune.HP, immune.FreezeRemain)
	}

	// 技能击杀分裂敌人时，本次技能不会命中新分裂出的子代
	cfgSplit := phase2BaseStage()
	cfgSplit.Skills = []SkillConfig{{ID: 1, Damage: 100, Radius: 100 * Scale}}
	cfgSplit.Enemies = []EnemyConfig{
		{ID: 1, HP: 10, Speed: 10 * Scale, SplitEnemyID: 2, SplitCount: 2},
		{ID: 2, HP: 5, Speed: 10 * Scale},
	}
	s2 := New(1, cfgSplit)
	parent := s2.newEnemy(cfgSplit.Enemies[0], 0, 500*Scale, -1, 0, 0, 0, 0)
	s2.enemies = append(s2.enemies, parent)
	s2.applySkill(Action{Tick: 0, Type: ActionSkill, Param: 1, TargetX: 500 * Scale, TargetY: 0})
	alive := 0
	for _, e := range s2.enemies {
		if e.Alive {
			alive++
			if e.HP != 5 {
				t.Fatalf("split child should keep full hp after skill snapshot: hp=%d", e.HP)
			}
		}
	}
	if !parent.Alive == false && alive != 2 {
		t.Fatalf("expected 2 alive split children, got %d", alive)
	}
}

// TestMultiPathWaveCallAndReward 验证多路径引用、提前召唤奖励一次性与波次奖励。
func TestMultiPathWaveCallAndReward(t *testing.T) {
	cfg := phase2BaseStage()
	cfg.Paths = [][]Point{
		{{X: 0, Y: 0}, {X: 1000 * Scale, Y: 0}},
		{{X: 0, Y: 300 * Scale}, {X: 1500 * Scale, Y: 300 * Scale}},
	}
	cfg.Path = nil
	cfg.Towers = nil
	cfg.Waves = []WaveConfig{
		{StartTick: 0, EnemyID: 1, Count: 2, IntervalTicks: 0, PathIndex: 1, RewardGold: 20},
		{StartTick: 50, EnemyID: 1, Count: 1, IntervalTicks: 0, PathIndex: 0, EarlyCallReward: 100, RewardGold: 5},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("multi-path stage invalid: %v", err)
	}

	// 提前召唤：剩余 25/50 tick 时获得一半基数，重复调用无效
	s := New(1, cfg)
	s.tick = 25
	s.callWave(1)
	if s.gold != cfg.StartGold+50 {
		t.Fatalf("early call bonus mismatch: gold=%d", s.gold)
	}
	if s.waves[1].startTick != 25 {
		t.Fatalf("early called wave should start immediately: start=%d", s.waves[1].startTick)
	}
	s.callWave(1)
	if s.gold != cfg.StartGold+50 {
		t.Fatalf("early call must only pay once: gold=%d", s.gold)
	}

	// 不造塔让所有敌人漏掉：波次奖励仍按波次完成发放；路径 1 敌人沿第二路径移动
	r := Run(1, cfg, []Action{{Tick: 0, Type: ActionCallWave, Param: 1}})
	if !r.Won || r.Killed != 0 || r.Leaked != 3 {
		t.Fatalf("unexpected no-tower result: %+v", r)
	}
	if r.Gold != cfg.StartGold+100+20+5 {
		t.Fatalf("gold should include early call + wave rewards: got=%d want=%d", r.Gold, cfg.StartGold+100+20+5)
	}
	// 额外路径总长度更长，漏怪结束 tick 应晚于单路径同波次
	shortCfg := cfg
	shortCfg.Paths = [][]Point{cfg.Paths[0]}
	shortCfg.Waves = []WaveConfig{{StartTick: 0, EnemyID: 1, Count: 1, IntervalTicks: 0, PathIndex: 0}}
	sShort := New(1, shortCfg)
	sShort.spawnWaves()
	eShort := sShort.enemies[0]
	for i := 0; i < 50; i++ {
		sShort.moveEnemies()
	}
	sLong := New(1, cfg)
	sLong.spawnWaves()
	var eLong *Enemy
	for _, e := range sLong.enemies {
		if e.ConfigID == 1 && e.WaveIdx == 0 {
			// 第 0 波的敌人走索引 1 的路径
			eLong = e
			break
		}
	}
	if eLong == nil || eLong.PathIdx != 1 {
		t.Fatalf("wave should spawn on path 1: %+v", eLong)
	}
	if sLong.pathTotal(1) <= sLong.pathTotal(0) {
		t.Fatalf("second path should be longer: %d <= %d", sLong.pathTotal(1), sLong.pathTotal(0))
	}
	_ = eShort
}

// TestEndlessModeDeterministic 验证无尽模式的确定性波次生成、缩放与结算。
func TestEndlessModeDeterministic(t *testing.T) {
	cfg := phase2BaseStage()
	cfg.Mode = ModeEndless
	cfg.MaxTick = 120
	cfg.BaseHP = 100000
	cfg.Waves = nil
	cfg.Towers[0].Range = 1000 * Scale
	cfg.Towers[0].Damage = 1000
	cfg.Towers[0].IntervalTicks = 1
	cfg.EndlessBaseCount = 2
	cfg.EndlessCountGrowth = 1
	cfg.EndlessWaveIntervalTicks = 20
	cfg.EndlessSpawnIntervalTicks = 5
	cfg.EndlessHPGrowthBP = 2000
	cfg.EndlessSpeedGrowthBP = 500
	cfg.EndlessRewardGrowthBP = 1000
	cfg.EndlessDamageGrowthBP = 500
	if err := cfg.Validate(); err != nil {
		t.Fatalf("endless stage invalid: %v", err)
	}
	actions := []Action{{Tick: 0, Type: ActionBuild, SlotID: 0, Param: 1}}
	first := Run(42, cfg, actions)
	if !first.Won || first.Ticks != cfg.MaxTick {
		t.Fatalf("endless should survive to max tick: %+v", first)
	}
	for i := 0; i < 10; i++ {
		if got := Run(42, cfg, actions); got != first {
			t.Fatalf("endless replay not deterministic: got %+v want %+v", got, first)
		}
	}
	// 走满 MaxTick 后应生成多波，且波次属性按系数递增
	s := New(42, cfg)
	for tick := int32(0); tick < 45; tick++ {
		s.spawnWaves()
		s.tick++
	}
	if len(s.waves) < 3 {
		t.Fatalf("endless should generate waves over time, got %d", len(s.waves))
	}
	if s.waves[1].hpScaleBP != 2000 || s.waves[2].hpScaleBP != 4000 {
		t.Fatalf("endless scaling mismatch: %d %d", s.waves[1].hpScaleBP, s.waves[2].hpScaleBP)
	}
	if s.waves[1].Count <= s.waves[0].Count {
		t.Fatalf("endless count should grow: %d -> %d", s.waves[0].Count, s.waves[1].Count)
	}
	// 无尽模式不允许提前召唤（没有静态波次表可提前）
	goldBefore := s.gold
	s.callWave(0)
	if s.gold != goldBefore {
		t.Fatalf("endless should ignore call wave: gold=%d", s.gold)
	}
	// 不同 seed 的波次数量抖动可不同但必须仍满足公式范围
	s1 := New(1, cfg)
	s2 := New(2, cfg)
	s1.spawnWaves()
	s2.spawnWaves()
	if len(s1.waves) != 1 || len(s2.waves) != 1 {
		t.Fatalf("both seeds should generate first wave")
	}
	if s1.waves[0].Count < 1 || s1.waves[0].Count > 3 {
		t.Fatalf("endless count jitter out of expected range: %d", s1.waves[0].Count)
	}
}

// TestValidateActionsStage2 验证新操作类型及参数的基础校验。
func TestValidateActionsStage2(t *testing.T) {
	actions := []Action{
		{Tick: 0, Type: ActionBuild, SlotID: 0, Param: 1},
		{Tick: 5, Type: ActionSkill, Param: 1, TargetX: 100, TargetY: 200},
		{Tick: 6, Type: ActionCallWave, Param: 0},
	}
	if err := ValidateActions(actions, 100); err != nil {
		t.Fatalf("valid stage2 actions rejected: %v", err)
	}
	if err := ValidateActions([]Action{{Tick: 0, Type: ActionSkill, Param: 0}}, 100); err == nil {
		t.Fatal("skill id 0 should be rejected")
	}
	if err := ValidateActions([]Action{{Tick: 0, Type: ActionCallWave, Param: -1}}, 100); err == nil {
		t.Fatal("negative wave index should be rejected")
	}
}
