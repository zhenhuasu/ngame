package engine

// Enemy 是运行时的敌人实例。
type Enemy struct {
	ID       int32
	ConfigID int32
	HP       int64
	Dist     int64 // 已沿路径行进的距离（定点）
	Speed    int64
	Damage   int64
	Reward   int64
	Alive    bool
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

// Simulation 持有单局战斗的完整状态。
type Simulation struct {
	cfg  Config
	rng  *Rand
	tick int32

	gold   int64
	baseHP int64

	enemies []*Enemy
	towers  []*Tower

	segLen   []int64 // 每段路径长度，预计算避免重复开方
	totalLen int64   // 路径总长度

	nextEnemyID int32
	nextTowerID int32

	killed int32
	leaked int32

	waveSpawned []int32
	waveTimer   []int32

	actions   []Action
	actionIdx int

	done bool
	won  bool
}

// New 构造一局模拟。配置应已通过 Validate。
func New(seed uint64, cfg Config) *Simulation {
	s := &Simulation{
		cfg:         cfg,
		rng:         NewRand(seed),
		gold:        cfg.StartGold,
		baseHP:      cfg.BaseHP,
		waveSpawned: make([]int32, len(cfg.Waves)),
		waveTimer:   make([]int32, len(cfg.Waves)),
	}
	for i := 0; i+1 < len(cfg.Path); i++ {
		l := isqrt(distSq(cfg.Path[i], cfg.Path[i+1]))
		s.segLen = append(s.segLen, l)
		s.totalLen += l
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
	switch a.Type {
	case ActionBuild:
		s.build(a.SlotID, a.Param)
	case ActionUpgrade:
		s.upgrade(a.SlotID)
	case ActionSell:
		s.sell(a.SlotID)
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

// spawnWaves 按波次配置刷怪。
func (s *Simulation) spawnWaves() {
	for i := range s.cfg.Waves {
		w := s.cfg.Waves[i]
		if s.tick < w.StartTick || s.waveSpawned[i] >= w.Count {
			continue
		}
		if s.waveTimer[i] > 0 {
			s.waveTimer[i]--
			continue
		}
		ec, ok := s.cfg.findEnemy(w.EnemyID)
		if !ok {
			continue
		}
		s.nextEnemyID++
		s.enemies = append(s.enemies, &Enemy{
			ID:       s.nextEnemyID,
			ConfigID: w.EnemyID,
			HP:       ec.HP,
			Speed:    ec.Speed,
			Damage:   ec.Damage,
			Reward:   ec.Reward,
			Alive:    true,
		})
		s.waveSpawned[i]++
		s.waveTimer[i] = w.IntervalTicks
	}
}

// moveEnemies 推进敌人位置；到达终点则对基地造成伤害并计为漏怪。
func (s *Simulation) moveEnemies() {
	for _, e := range s.enemies {
		if !e.Alive {
			continue
		}
		e.Dist += e.Speed
		if e.Dist >= s.totalLen {
			s.baseHP -= e.Damage
			if s.baseHP < 0 {
				s.baseHP = 0
			}
			e.Alive = false
			s.leaked++
		}
	}
}

// towerAttack 让所有塔攻击。目标选择规则固定：射程内行进距离最远者，
// 距离相同取 ID 较小者，保证重放一致。
func (s *Simulation) towerAttack() {
	for _, t := range s.towers {
		if !t.Alive {
			continue
		}
		tc, ok := s.cfg.findTower(t.ConfigID)
		if !ok {
			continue
		}
		if t.Cooldown > 0 {
			t.Cooldown--
			continue
		}
		r2 := tc.Range * tc.Range
		var target *Enemy
		for _, e := range s.enemies {
			if !e.Alive {
				continue
			}
			if distSq(s.posAt(e.Dist), Point{X: t.X, Y: t.Y}) > r2 {
				continue
			}
			if target == nil || e.Dist > target.Dist || (e.Dist == target.Dist && e.ID < target.ID) {
				target = e
			}
		}
		if target == nil {
			continue
		}
		target.HP -= tc.Damage * int64(t.Level)
		if target.HP <= 0 {
			target.Alive = false
			s.killed++
			s.gold += target.Reward
		}
		t.Cooldown = tc.IntervalTicks
	}
}

// posAt 返回沿路径行进 dist 后的定点坐标。
func (s *Simulation) posAt(dist int64) Point {
	if len(s.cfg.Path) == 0 {
		return Point{}
	}
	if dist <= 0 {
		return s.cfg.Path[0]
	}
	remain := dist
	for i := 0; i < len(s.segLen); i++ {
		if remain <= s.segLen[i] {
			from := s.cfg.Path[i]
			to := s.cfg.Path[i+1]
			l := s.segLen[i]
			if l == 0 {
				return to
			}
			return Point{
				X: from.X + (to.X-from.X)*remain/l,
				Y: from.Y + (to.Y-from.Y)*remain/l,
			}
		}
		remain -= s.segLen[i]
	}
	return s.cfg.Path[len(s.cfg.Path)-1]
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
	allSpawned := true
	for i := range s.cfg.Waves {
		if s.waveSpawned[i] < s.cfg.Waves[i].Count {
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
	return Result{
		Won:    s.won,
		Stars:  s.calcStars(),
		Killed: s.killed,
		Leaked: s.leaked,
		BaseHP: s.baseHP,
		Ticks:  s.tick,
		Gold:   s.gold,
	}
}

// calcStars 依据基地剩余血量比例计算星级。
func (s *Simulation) calcStars() int32 {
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
