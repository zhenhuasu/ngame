package engine

// Enemy 是运行时的敌人实例。
type Enemy struct {
	ID       int32
	ConfigID int32
	WaveIdx  int32
	PathIdx  int32
	HP       int64
	MaxHP    int64
	Dist     int64 // 已沿路径行进的距离（定点）
	Speed    int64
	Damage   int64
	Reward   int64
	Alive    bool

	// 阶段二机制运行时字段；零值等价于阶段一行为。
	Armor         int64
	MagicResist   int64
	Shield        int64
	Flying        bool
	Boss          bool
	HealPerTick   int64
	ImmuneToSlow  bool
	EnragePercent int32
	Enraged       bool
	SplitEnemyID  int32
	SplitCount    int32

	// 控制状态：减速按最强效果覆盖，眩晕与冰冻期间停止移动。
	SlowPercent   int32
	SlowRemaining int32
	StunRemaining int32
	FreezeRemain  int32

	// AttackCooldown 仅竞技场进攻单位使用：攻击防守塔后的剩余冷却 tick。
	AttackCooldown int32
}

// Tower 是运行时的防御塔实例。
type Tower struct {
	ID       int32
	SlotID   int32
	ConfigID int32
	Level    int32
	X, Y     int64
	Cooldown int32 // 距离下次可攻击还剩的 tick
	Alive    bool
}

// runtimeWave 是波次的运行时状态，同时承载静态 WaveConfig 与生成/结算进度。
//
// 无尽模式的波次在运行时按确定性公式生成，因此统一用 runtimeWave 管理，
// 旧模式由 cfg.Waves 初始化，逻辑与阶段一保持一致。
type runtimeWave struct {
	WaveConfig
	startTick     int32
	spawned       int32
	alive         int32
	timer         int32
	rewarded      bool
	hpScaleBP     int64
	speedScaleBP  int64
	rewardScaleBP int64
	damageScaleBP int64
}

// Simulation 持有单局战斗的完整状态。
type Simulation struct {
	cfg  Config
	rng  *Rand
	seed uint64
	tick int32

	gold   int64
	baseHP int64

	enemies []*Enemy
	towers  []*Tower

	// paths 预计算每条路径的分段长度与总长度，避免重复开方。
	paths []pathData

	nextEnemyID int32
	nextTowerID int32

	killed int32
	leaked int32

	waves []runtimeWave

	skillReady []int32
	skillIndex map[int32]int

	nextEndlessWave  int32
	nextEndlessStart int32

	actions   []Action
	actionIdx int

	done bool
	won  bool

	// 竞技场模式运行时状态；非 arena 模式保持零值，不影响旧模式重放。
	arenaTowers      []*arenaTower
	arenaUnitCD      []int32
	arenaDefReady    []int32
	arenaDeployReady int32
}

// New 构造一局模拟。配置应已通过 Validate。
func New(seed uint64, cfg Config) *Simulation {
	s := &Simulation{
		cfg:        cfg,
		rng:        NewRand(seed),
		seed:       seed,
		gold:       cfg.StartGold,
		baseHP:     cfg.BaseHP,
		skillReady: make([]int32, len(cfg.Skills)),
		skillIndex: make(map[int32]int, len(cfg.Skills)),
	}
	for i := range cfg.Skills {
		s.skillIndex[cfg.Skills[i].ID] = i
	}
	s.paths = buildPaths(cfg.effectivePaths())
	if normalizeMode(cfg.Mode) == ModeArena {
		s.initArena()
	}
	if normalizeMode(cfg.Mode) == ModeEndless {
		// 无尽模式波次在运行时生成，忽略静态 Waves。
		s.waves = make([]runtimeWave, 0, 8)
	} else {
		s.waves = make([]runtimeWave, len(cfg.Waves))
		for i, w := range cfg.Waves {
			s.waves[i] = runtimeWave{WaveConfig: w, startTick: w.StartTick}
		}
	}
	return s
}

// Run 以给定 seed、配置与操作序列跑完整局，返回结算结果。
// 这是客户端与服务端共享的唯一入口：客户端本地跑，服务端重放校验。
func Run(seed uint64, cfg Config, actions []Action) Result {
	s := New(seed, cfg)
	s.actions = actions
	for !s.done {
		s.Step()
	}
	return s.Result()
}

// Step 推进一个逻辑 tick。顺序固定，保证确定性：
// 应用操作 → 刷怪 → 敌人移动 → 塔攻击 → 清理 → 判定。
func (s *Simulation) Step() {
	if s.done {
		return
	}
	if normalizeMode(s.cfg.Mode) == ModeArena {
		s.stepArena()
		return
	}
	s.applyActions()
	s.spawnWaves()
	s.moveEnemies()
	s.towerAttack()
	s.compactEnemies()
	s.tick++
	s.checkEnd()
}

// applyActions 应用当前 tick 的操作。要求 actions 已按 tick 非递减排序。
func (s *Simulation) applyActions() {
	for s.actionIdx < len(s.actions) && s.actions[s.actionIdx].Tick == s.tick {
		s.applyAction(s.actions[s.actionIdx])
		s.actionIdx++
	}
}

func (s *Simulation) applyAction(a Action) {
	if normalizeMode(s.cfg.Mode) == ModeArena {
		switch a.Type {
		case ActionDeploy:
			s.arenaDeploy(a)
		case ActionSkill:
			s.arenaCastAttackerSkill(a)
		}
		return
	}
	switch a.Type {
	case ActionBuild:
		s.build(a.SlotID, a.Param)
	case ActionUpgrade:
		s.upgrade(a.SlotID)
	case ActionSell:
		s.sell(a.SlotID)
	case ActionSkill:
		s.applySkill(a)
	case ActionCallWave:
		s.callWave(a.Param)
	}
}

// build 在建造点建塔。非法操作（点越界/已占用/金币不足）直接忽略，
// 服务端重放时据此自然完成资源校验。
func (s *Simulation) build(slotID, towerID int32) {
	if slotID < 0 || int(slotID) >= len(s.cfg.Slots) {
		return
	}
	if s.towerAtSlot(slotID) != nil {
		return
	}
	tc, ok := s.cfg.findTower(towerID)
	if !ok || s.gold < tc.Cost {
		return
	}
	s.gold -= tc.Cost
	slot := s.cfg.Slots[slotID]
	s.nextTowerID++
	s.towers = append(s.towers, &Tower{
		ID:       s.nextTowerID,
		SlotID:   slotID,
		ConfigID: towerID,
		Level:    1,
		X:        slot.X,
		Y:        slot.Y,
		Alive:    true,
	})
}

// upgrade 升级建造点上的塔。
func (s *Simulation) upgrade(slotID int32) {
	t := s.towerAtSlot(slotID)
	if t == nil {
		return
	}
	tc, ok := s.cfg.findTower(t.ConfigID)
	if !ok || t.Level >= tc.MaxLevel {
		return
	}
	cost := tc.UpgradeCost * int64(t.Level)
	if s.gold < cost {
		return
	}
	s.gold -= cost
	t.Level++
}

// sell 出售建造点上的塔，按投入的一半返还金币。
func (s *Simulation) sell(slotID int32) {
	t := s.towerAtSlot(slotID)
	if t == nil {
		return
	}
	tc, ok := s.cfg.findTower(t.ConfigID)
	if !ok {
		return
	}
	s.gold += tc.Cost * int64(t.Level) / 2
	t.Alive = false
}

func (s *Simulation) towerAtSlot(slotID int32) *Tower {
	for _, t := range s.towers {
		if t.Alive && t.SlotID == slotID {
			return t
		}
	}
	return nil
}

// compactEnemies 原地压缩，移除已死亡敌人，保持原有顺序。
func (s *Simulation) compactEnemies() {
	alive := s.enemies[:0]
	for _, e := range s.enemies {
		if e.Alive {
			alive = append(alive, e)
		}
	}
	s.enemies = alive
}

// checkEnd 判定战斗是否结束。
func (s *Simulation) checkEnd() {
	if s.baseHP <= 0 {
		s.done, s.won = true, false
		return
	}
	if normalizeMode(s.cfg.Mode) == ModeEndless {
		// 无尽模式没有“全部波次刷完”这一终点，坚持到 MaxTick 且基地存活即视为通关。
		if s.tick >= s.cfg.MaxTick {
			s.done, s.won = true, true
		}
		return
	}
	allSpawned := true
	for i := range s.waves {
		if s.waves[i].spawned < s.waves[i].Count {
			allSpawned = false
			break
		}
	}
	if allSpawned && len(s.enemies) == 0 {
		s.done, s.won = true, true
		return
	}
	if s.tick >= s.cfg.MaxTick {
		s.done, s.won = true, false
	}
}

// Result 返回当前结算结果。
func (s *Simulation) Result() Result {
	res := Result{
		Won:    s.won,
		Stars:  s.calcStars(),
		Killed: s.killed,
		Leaked: s.leaked,
		BaseHP: s.baseHP,
		Ticks:  s.tick,
		Gold:   s.gold,
	}
	if normalizeMode(s.cfg.Mode) == ModeArena {
		res.DestroyedTowers = s.arenaDestroyedTowers()
		res.DefenseBaseHP = s.baseHP
	}
	return res
}

// arenaDestroyedTowers 统计被摧毁且血量归零的防守塔数量。
func (s *Simulation) arenaDestroyedTowers() int32 {
	var n int32
	for _, t := range s.arenaTowers {
		if !t.Alive && t.HP <= 0 {
			n++
		}
	}
	return n
}

// calcStars 依据基地剩余血量比例计算星级。
func (s *Simulation) calcStars() int32 {
	if normalizeMode(s.cfg.Mode) == ModeArena {
		if s.won {
			return 3
		}
		return 0
	}
	if !s.won {
		return 0
	}
	pct := s.baseHP * 100 / s.cfg.BaseHP
	switch {
	case pct >= 90:
		return 3
	case pct >= 50:
		return 2
	default:
		return 1
	}
}
