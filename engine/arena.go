package engine

import "fmt"

// 竞技场模式说明：
// 进攻方用军费在路径起点部署兵种，兵种沿路径推进并攻击射程内的防守塔，
// 到达终点后对防守基地造成伤害；防守方塔自动攻击进攻单位，防守技能按冷却
// 自动释放。MaxTick 内摧毁防守基地（baseHP<=0）则进攻方胜，否则防守方胜。

// ArenaConfig 是竞技场模式的附加配置，仅 Mode=arena 时生效。
//
// 防守阵容（槽位/塔/等级/技能）由服务端从玩家版本化快照注入 DefenderTowers
// 与 DefenderSkills，客户端拿到的有效配置与服务端重放使用同一份内容，
// 因此双端模拟结果完全一致。
type ArenaConfig struct {
	// DefenderTowers 是防守方阵容快照：槽位、塔配置 ID 与真实等级。
	DefenderTowers []ArenaTowerConfig `json:"defender_towers,omitempty"`
	// AttackerUnits 是允许进攻方部署的兵种及花费/冷却/对塔攻击参数。
	AttackerUnits []ArenaUnitConfig `json:"attacker_units,omitempty"`
	// AttackerSkills / DefenderSkills 引用 Config.Skills 中的技能 ID，区分归属。
	AttackerSkills []int32 `json:"attacker_skills,omitempty"`
	DefenderSkills []int32 `json:"defender_skills,omitempty"`
	// DeployCooldownTicks 是任意部署操作之间的全局冷却（<=0 表示不限制）。
	DeployCooldownTicks int32 `json:"deploy_cooldown_ticks,omitempty"`
	// TowerHPBase/TowerHPPerLevel 决定防守塔血量：Base + PerLevel*(level-1)。
	TowerHPBase     int64 `json:"tower_hp_base,omitempty"`
	TowerHPPerLevel int64 `json:"tower_hp_per_level,omitempty"`
	// DefenderSkillIntervalTicks 是防守技能未配置 CooldownTicks 时的默认释放间隔。
	DefenderSkillIntervalTicks int32 `json:"defender_skill_interval_ticks,omitempty"`
}

// ArenaTowerConfig 描述防守阵容中的一座塔。
type ArenaTowerConfig struct {
	SlotID  int32 `json:"slot_id"`
	TowerID int32 `json:"tower_id"`
	Level   int32 `json:"level"`
}

// ArenaUnitConfig 描述可部署的进攻兵种。
type ArenaUnitConfig struct {
	EnemyID             int32 `json:"enemy_id"`
	Cost                int64 `json:"cost"`
	CooldownTicks       int32 `json:"cooldown_ticks,omitempty"`
	MaxAlive            int32 `json:"max_alive,omitempty"`
	TowerDamage         int64 `json:"tower_damage,omitempty"`
	AttackIntervalTicks int32 `json:"attack_interval_ticks,omitempty"`
	AttackRange         int64 `json:"attack_range,omitempty"`
	// BaseDamage 是兵种抵达终点时对防守基地造成的伤害；未配置时回退为 Enemy.Damage。
	// 竞技场单独配置该值，避免复用 PvE 的漏怪伤害导致基地几乎无法被摧毁。
	BaseDamage int64 `json:"base_damage,omitempty"`
}

// arenaTower 是竞技场中可被摧毁的防守塔运行时状态。
type arenaTower struct {
	ID       int32
	SlotID   int32
	ConfigID int32
	Level    int32
	X, Y     int64
	HP       int64
	MaxHP    int64
	Cooldown int32
	Alive    bool
}

// initArena 在 New 中初始化竞技场运行时状态；非 arena 模式直接跳过。
func (s *Simulation) initArena() {
	if normalizeMode(s.cfg.Mode) != ModeArena || s.cfg.Arena == nil {
		return
	}
	ac := s.cfg.Arena
	s.arenaTowers = make([]*arenaTower, 0, len(ac.DefenderTowers))
	for _, dt := range ac.DefenderTowers {
		if _, ok := s.cfg.findTower(dt.TowerID); !ok {
			continue
		}
		if dt.SlotID < 0 || int(dt.SlotID) >= len(s.cfg.Slots) {
			continue
		}
		level := dt.Level
		if level <= 0 {
			level = 1
		}
		hp := ac.TowerHPBase
		if hp <= 0 {
			hp = 1000
		}
		if ac.TowerHPPerLevel > 0 && level > 1 {
			hp += ac.TowerHPPerLevel * int64(level-1)
		}
		slot := s.cfg.Slots[dt.SlotID]
		s.arenaTowers = append(s.arenaTowers, &arenaTower{
			ID:       int32(len(s.arenaTowers) + 1),
			SlotID:   dt.SlotID,
			ConfigID: dt.TowerID,
			Level:    level,
			X:        slot.X,
			Y:        slot.Y,
			HP:       hp,
			MaxHP:    hp,
			Alive:    true,
		})
	}
	s.arenaUnitCD = make([]int32, len(ac.AttackerUnits))
	s.arenaDefReady = make([]int32, len(ac.DefenderSkills))
	interval := ac.DefenderSkillIntervalTicks
	if interval <= 0 {
		interval = 100
	}
	for i, id := range ac.DefenderSkills {
		cd := interval
		if sk, ok := s.findSkill(id); ok && sk.CooldownTicks > 0 {
			cd = sk.CooldownTicks
		}
		s.arenaDefReady[i] = cd
	}
}

// findSkill 按技能 ID 返回技能配置。
func (s *Simulation) findSkill(id int32) (SkillConfig, bool) {
	for _, sk := range s.cfg.Skills {
		if sk.ID == id {
			return sk, true
		}
	}
	return SkillConfig{}, false
}

// stepArena 推进一个竞技场 tick，顺序固定以保证双端确定性：
// 玩家操作 → 防守塔攻击 → 防守技能 → 进攻单位移动/攻击/进基地 → 清理 → 判定。
func (s *Simulation) stepArena() {
	if s.arenaDeployReady > 0 {
		s.arenaDeployReady--
	}
	for i := range s.arenaUnitCD {
		if s.arenaUnitCD[i] > 0 {
			s.arenaUnitCD[i]--
		}
	}
	s.applyActions()
	s.arenaDefenderTowersAttack()
	s.arenaDefenderSkills()
	s.arenaMoveUnits()
	s.compactEnemies()
	s.tick++
	s.checkArenaEnd()
}

// checkArenaEnd 判定竞技场结束：基地被摧毁则攻方胜，超时基地存活则守方胜。
func (s *Simulation) checkArenaEnd() {
	if s.baseHP <= 0 {
		s.done, s.won = true, true
		return
	}
	if s.tick >= s.cfg.MaxTick {
		s.done, s.won = true, false
	}
}

// arenaDefenderTowersAttack 让存活的防守塔按射程攻击路径上最靠前的进攻单位。
func (s *Simulation) arenaDefenderTowersAttack() {
	for _, t := range s.arenaTowers {
		if !t.Alive {
			continue
		}
		if t.Cooldown > 0 {
			t.Cooldown--
			continue
		}
		tc, ok := s.cfg.findTower(t.ConfigID)
		if !ok {
			continue
		}
		var target *Enemy
		r2 := tc.Range * tc.Range
		towerPos := Point{X: t.X, Y: t.Y}
		for _, e := range s.enemies {
			if !e.Alive || !canHit(tc, e) {
				continue
			}
			if distSq(s.posAt(e.PathIdx, e.Dist), towerPos) > r2 {
				continue
			}
			if target == nil || e.Dist > target.Dist || (e.Dist == target.Dist && e.ID < target.ID) {
				target = e
			}
		}
		if target == nil {
			continue
		}
		dmg := tc.Damage * int64(t.Level)
		if dmg > 0 {
			hit := mitigate(dmg, tc.DamageType, target)
			s.arenaDamageUnit(target, hit)
			if target.Alive {
				if tc.SlowPercent > 0 && tc.SlowTicks > 0 && !target.ImmuneToSlow {
					if target.SlowRemaining <= 0 || tc.SlowPercent >= target.SlowPercent {
						target.SlowPercent = tc.SlowPercent
						target.SlowRemaining = tc.SlowTicks
					}
				}
				if tc.StunTicks > target.StunRemaining {
					target.StunRemaining = tc.StunTicks
				}
			}
		}
		t.Cooldown = tc.IntervalTicks
	}
}

// arenaDefenderSkills 按冷却自动释放防守技能，对所有存活进攻单位造成真实伤害并施加冻结。
func (s *Simulation) arenaDefenderSkills() {
	ac := s.cfg.Arena
	if ac == nil {
		return
	}
	interval := ac.DefenderSkillIntervalTicks
	if interval <= 0 {
		interval = 100
	}
	for i, id := range ac.DefenderSkills {
		if s.arenaDefReady[i] > 0 {
			s.arenaDefReady[i]--
			continue
		}
		sk, ok := s.findSkill(id)
		if !ok {
			continue
		}
		for _, e := range s.enemies {
			if !e.Alive {
				continue
			}
			if sk.Damage > 0 {
				s.arenaSkillDamageUnit(e, sk.Damage)
			}
			if e.Alive && sk.FreezeTicks > 0 && !e.ImmuneToSlow && sk.FreezeTicks > e.FreezeRemain {
				e.FreezeRemain = sk.FreezeTicks
			}
		}
		cd := sk.CooldownTicks
		if cd <= 0 {
			cd = interval
		}
		s.arenaDefReady[i] = cd
	}
}

// arenaMoveUnits 推进进攻单位：优先攻击射程内最近的防守塔，否则沿路径前进；
// 到达终点后对防守基地造成配置伤害并移除单位。
func (s *Simulation) arenaMoveUnits() {
	ac := s.cfg.Arena
	if ac == nil {
		return
	}
	for _, e := range s.enemies {
		if !e.Alive {
			continue
		}
		if e.StunRemaining > 0 {
			e.StunRemaining--
			continue
		}
		if e.FreezeRemain > 0 {
			e.FreezeRemain--
			continue
		}
		unitCfg, ok := s.arenaUnitByEnemy(e.ConfigID)
		if !ok {
			e.Alive = false
			continue
		}
		// 路径位置用于判断与塔的距离。
		pos := s.posAt(e.PathIdx, e.Dist)
		tower := s.arenaNearestTowerInRange(pos, unitCfg.AttackRange)
		if tower != nil && unitCfg.TowerDamage > 0 {
			if e.AttackCooldown > 0 {
				e.AttackCooldown--
				continue
			}
			s.arenaDamageTower(tower, unitCfg.TowerDamage)
			cd := unitCfg.AttackIntervalTicks
			if cd <= 0 {
				cd = 10
			}
			e.AttackCooldown = cd
			continue
		}
		if e.AttackCooldown > 0 {
			e.AttackCooldown--
		}
		speed := e.Speed
		if e.SlowRemaining > 0 {
			speed = speed * int64(100-e.SlowPercent) / 100
		}
		e.Dist += speed
		if e.SlowRemaining > 0 {
			e.SlowRemaining--
			if e.SlowRemaining == 0 {
				e.SlowPercent = 0
			}
		}
		if e.Dist >= s.pathTotal(e.PathIdx) {
			e.Alive = false
			baseDmg := unitCfg.BaseDamage
			if baseDmg <= 0 {
				// 兼容未配置 BaseDamage 的旧竞技场配置。
				baseDmg = e.Damage
			}
			if baseDmg <= 0 {
				baseDmg = 1
			}
			s.baseHP -= baseDmg
			if s.baseHP < 0 {
				s.baseHP = 0
			}
			s.leaked++
		}
	}
}

// arenaNearestTowerInRange 返回单位射程内最近的存活防守塔；同距离取 ID 较小者。
func (s *Simulation) arenaNearestTowerInRange(pos Point, attackRange int64) *arenaTower {
	if attackRange <= 0 {
		return nil
	}
	r2 := attackRange * attackRange
	var best *arenaTower
	var bestDist int64
	for _, t := range s.arenaTowers {
		if !t.Alive {
			continue
		}
		d := distSq(pos, Point{X: t.X, Y: t.Y})
		if d > r2 {
			continue
		}
		if best == nil || d < bestDist || (d == bestDist && t.ID < best.ID) {
			best, bestDist = t, d
		}
	}
	return best
}

// arenaDamageTower 对防守塔造成伤害并在血量归零时标记摧毁。
func (s *Simulation) arenaDamageTower(t *arenaTower, dmg int64) {
	if !t.Alive || dmg <= 0 {
		return
	}
	t.HP -= dmg
	if t.HP <= 0 {
		t.HP = 0
		t.Alive = false
	}
}

// arenaDamageUnit 对进攻单位造成受抗性减免的伤害，死亡时计入 killed。
func (s *Simulation) arenaDamageUnit(e *Enemy, dmg int64) {
	if !e.Alive || dmg <= 0 {
		return
	}
	if e.Shield > 0 {
		absorb := dmg
		if absorb > e.Shield {
			absorb = e.Shield
		}
		e.Shield -= absorb
		dmg -= absorb
	}
	if dmg > 0 {
		e.HP -= dmg
		if e.HP <= 0 {
			e.Alive = false
			s.killed++
		}
	}
}

// arenaSkillDamageUnit 对进攻单位造成无视抗性的技能伤害。
func (s *Simulation) arenaSkillDamageUnit(e *Enemy, dmg int64) {
	s.arenaDamageUnit(e, dmg)
}

// arenaUnitByEnemy 按兵种配置 ID 查找竞技场部署参数。
func (s *Simulation) arenaUnitByEnemy(enemyID int32) (ArenaUnitConfig, bool) {
	ac := s.cfg.Arena
	if ac == nil {
		return ArenaUnitConfig{}, false
	}
	for _, u := range ac.AttackerUnits {
		if u.EnemyID == enemyID {
			return u, true
		}
	}
	return ArenaUnitConfig{}, false
}

// arenaDeploy 处理部署操作：校验兵种、军费、全局/单兵种冷却与存活上限后生成单位。
func (s *Simulation) arenaDeploy(a Action) {
	ac := s.cfg.Arena
	if ac == nil {
		return
	}
	unitIdx := -1
	for i, u := range ac.AttackerUnits {
		if u.EnemyID == a.Param {
			unitIdx = i
			break
		}
	}
	if unitIdx < 0 {
		return
	}
	unitCfg := ac.AttackerUnits[unitIdx]
	if s.gold < unitCfg.Cost {
		return
	}
	if s.arenaDeployReady > 0 {
		return
	}
	if s.arenaUnitCD[unitIdx] > 0 {
		return
	}
	if unitCfg.MaxAlive > 0 {
		alive := 0
		for _, e := range s.enemies {
			if e.Alive && e.ConfigID == unitCfg.EnemyID {
				alive++
			}
		}
		if int32(alive) >= unitCfg.MaxAlive {
			return
		}
	}
	if a.SlotID < 0 || int(a.SlotID) >= len(s.paths) {
		return
	}
	ec, ok := s.cfg.findEnemy(unitCfg.EnemyID)
	if !ok {
		return
	}
	s.gold -= unitCfg.Cost
	unit := s.newEnemy(ec, a.SlotID, 0, -1, 0, 0, 0, 0)
	unit.Reward = 0
	s.enemies = append(s.enemies, unit)
	s.arenaUnitCD[unitIdx] = unitCfg.CooldownTicks
	s.arenaDeployReady = ac.DeployCooldownTicks
}

// arenaCastAttackerSkill 处理进攻方技能：仅允许使用 AttackerSkills 白名单，
// 对范围内（self 为全部）存活防守塔造成真实伤害并扣除军费。
func (s *Simulation) arenaCastAttackerSkill(a Action) {
	ac := s.cfg.Arena
	if ac == nil {
		return
	}
	allowed := false
	for _, id := range ac.AttackerSkills {
		if id == a.Param {
			allowed = true
			break
		}
	}
	if !allowed {
		return
	}
	idx, ok := s.skillIndex[a.Param]
	if !ok {
		return
	}
	sk := s.cfg.Skills[idx]
	if s.tick < s.skillReady[idx] {
		return
	}
	if sk.GoldCost > 0 && s.gold < sk.GoldCost {
		return
	}
	mode := normalizeSkillTarget(sk.TargetMode)
	var center Point
	switch mode {
	case SkillTargetSlot:
		if a.SlotID < 0 || int(a.SlotID) >= len(s.cfg.Slots) {
			return
		}
		center = s.cfg.Slots[a.SlotID]
	case SkillTargetSelf:
	default:
		center = Point{X: a.TargetX, Y: a.TargetY}
	}
	if sk.GoldCost > 0 {
		s.gold -= sk.GoldCost
	}
	s.skillReady[idx] = s.tick + sk.CooldownTicks
	if sk.Damage <= 0 {
		return
	}
	for _, t := range s.arenaTowers {
		if !t.Alive {
			continue
		}
		if mode != SkillTargetSelf {
			if sk.Radius <= 0 {
				continue
			}
			if distSq(Point{X: t.X, Y: t.Y}, center) > sk.Radius*sk.Radius {
				continue
			}
		}
		s.arenaDamageTower(t, sk.Damage)
	}
}

// validateArenaConfig 校验竞技场附加配置的引用完整性与取值范围。
func validateArenaConfig(c *Config) error {
	a := c.Arena
	if a == nil {
		return fmt.Errorf("engine: arena mode requires arena config")
	}
	if a.DeployCooldownTicks < 0 || a.TowerHPBase < 0 || a.TowerHPPerLevel < 0 || a.DefenderSkillIntervalTicks < 0 {
		return fmt.Errorf("engine: arena params must not be negative")
	}
	towerIDs := make(map[int32]TowerConfig, len(c.Towers))
	for _, t := range c.Towers {
		towerIDs[t.ID] = t
	}
	seenSlot := make(map[int32]struct{}, len(a.DefenderTowers))
	for _, dt := range a.DefenderTowers {
		if _, ok := towerIDs[dt.TowerID]; !ok {
			return fmt.Errorf("engine: arena defender tower %d unknown", dt.TowerID)
		}
		if dt.SlotID < 0 || int(dt.SlotID) >= len(c.Slots) {
			return fmt.Errorf("engine: arena defender slot %d out of range", dt.SlotID)
		}
		if dt.Level <= 0 {
			return fmt.Errorf("engine: arena defender tower %d level must be positive", dt.TowerID)
		}
		if _, dup := seenSlot[dt.SlotID]; dup {
			return fmt.Errorf("engine: arena duplicate defender slot %d", dt.SlotID)
		}
		seenSlot[dt.SlotID] = struct{}{}
	}
	enemyIDs := make(map[int32]struct{}, len(c.Enemies))
	for _, e := range c.Enemies {
		enemyIDs[e.ID] = struct{}{}
	}
	unitIDs := make(map[int32]struct{}, len(a.AttackerUnits))
	for _, u := range a.AttackerUnits {
		if _, ok := enemyIDs[u.EnemyID]; !ok {
			return fmt.Errorf("engine: arena unit %d unknown enemy", u.EnemyID)
		}
		if _, dup := unitIDs[u.EnemyID]; dup {
			return fmt.Errorf("engine: arena duplicate unit %d", u.EnemyID)
		}
		unitIDs[u.EnemyID] = struct{}{}
		if u.Cost < 0 || u.CooldownTicks < 0 || u.MaxAlive < 0 || u.TowerDamage < 0 ||
			u.AttackIntervalTicks < 0 || u.AttackRange < 0 || u.BaseDamage < 0 {
			return fmt.Errorf("engine: arena unit %d has negative param", u.EnemyID)
		}
	}
	skillIDs := make(map[int32]struct{}, len(c.Skills))
	for _, sk := range c.Skills {
		skillIDs[sk.ID] = struct{}{}
	}
	for _, id := range append(append([]int32{}, a.AttackerSkills...), a.DefenderSkills...) {
		if _, ok := skillIDs[id]; !ok {
			return fmt.Errorf("engine: arena skill %d unknown", id)
		}
	}
	return nil
}
