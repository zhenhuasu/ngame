package engine

import "sort"

// canHit 判断防御塔能否选中该敌人（飞行单位需要塔显式允许对空）。
func canHit(tc TowerConfig, e *Enemy) bool {
	if e.Flying && !tc.CanTargetAir {
		return false
	}
	return true
}

// mitigate 按伤害类型与抗性计算减伤后的伤害；抗性为万分比系数，最低造成 1 点伤害。
func mitigate(dmg int64, damageType string, e *Enemy) int64 {
	if dmg <= 0 {
		return 0
	}
	switch normalizeDamageType(damageType) {
	case DamageTypeTrue:
		return dmg
	case DamageTypeMagic:
		if e.MagicResist <= 0 {
			return dmg
		}
		out := dmg * 10000 / (10000 + e.MagicResist)
		if out < 1 {
			out = 1
		}
		return out
	default:
		if e.Armor <= 0 {
			return dmg
		}
		out := dmg * 10000 / (10000 + e.Armor)
		if out < 1 {
			out = 1
		}
		return out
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
		primary := s.selectPrimary(t, tc)
		if primary == nil {
			continue
		}
		targets := s.selectTargets(t, tc, primary)
		if len(targets) == 0 {
			continue
		}
		dmg := tc.Damage * int64(t.Level)
		// 仅在配置暴击概率时消耗随机源，避免改变旧配置（CritChanceBP=0）的重放轨迹。
		if tc.CritChanceBP > 0 && dmg > 0 && s.rng.Intn(10000) < int(tc.CritChanceBP) {
			mult := tc.CritMultiplierBP
			if mult <= 0 {
				mult = 15000
			}
			dmg = dmg * mult / 10000
			if dmg < 1 {
				dmg = 1
			}
		}
		for _, target := range targets {
			if !target.Alive {
				continue
			}
			s.applyTowerHit(target, tc, dmg)
		}
		t.Cooldown = tc.IntervalTicks
	}
}

// selectPrimary 按与阶段一完全一致的规则选择主目标：
// 射程内（可命中）行进距离最远者，距离相同取 ID 较小者。
func (s *Simulation) selectPrimary(t *Tower, tc TowerConfig) *Enemy {
	r2 := tc.Range * tc.Range
	towerPos := Point{X: t.X, Y: t.Y}
	var target *Enemy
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
	return target
}

// selectTargets 按攻击模式确定本次攻击的命中目标列表。
//
// 单目标模式完全保持阶段一逻辑；范围/穿透/连锁模式均在主目标确定后
// 以固定排序规则挑选额外目标（排序带 ID 兜底，保证双端结果一致）。
func (s *Simulation) selectTargets(t *Tower, tc TowerConfig, primary *Enemy) []*Enemy {
	mode := normalizeAttackMode(tc.AttackMode)
	switch mode {
	case AttackModeAOE:
		return s.selectAOETargets(tc, primary)
	case AttackModePierce:
		return s.selectPierceTargets(t, tc, primary)
	case AttackModeChain:
		return s.selectChainTargets(tc, primary)
	default:
		return []*Enemy{primary}
	}
}

// selectAOETargets 以主目标为中心，在 SplashRadius 内挑选额外目标。
func (s *Simulation) selectAOETargets(tc TowerConfig, primary *Enemy) []*Enemy {
	targets := []*Enemy{primary}
	if tc.SplashRadius <= 0 {
		return targets
	}
	center := s.posAt(primary.PathIdx, primary.Dist)
	r2 := tc.SplashRadius * tc.SplashRadius
	extras := make([]*Enemy, 0, 8)
	for _, e := range s.enemies {
		if !e.Alive || e == primary || !canHit(tc, e) {
			continue
		}
		if distSq(s.posAt(e.PathIdx, e.Dist), center) <= r2 {
			extras = append(extras, e)
		}
	}
	sort.SliceStable(extras, func(i, j int) bool {
		if extras[i].Dist != extras[j].Dist {
			return extras[i].Dist > extras[j].Dist
		}
		return extras[i].ID < extras[j].ID
	})
	targets = append(targets, extras...)
	if tc.MaxTargets > 0 && len(targets) > int(tc.MaxTargets) {
		targets = targets[:tc.MaxTargets]
	}
	return targets
}

// selectPierceTargets 沿塔指向主目标的射线挑选走廊内的目标。
//
// SplashRadius 作为走廊半宽；候选必须仍在塔射程内、位于射线前方且到射线的
// 垂直距离不超过半宽。命中顺序按沿射线投影由近到远、再按 ID 升序。
func (s *Simulation) selectPierceTargets(t *Tower, tc TowerConfig, primary *Enemy) []*Enemy {
	targets := []*Enemy{primary}
	if tc.SplashRadius <= 0 {
		return targets
	}
	pPos := s.posAt(primary.PathIdx, primary.Dist)
	dx := pPos.X - t.X
	dy := pPos.Y - t.Y
	dirLen := isqrt(dx*dx + dy*dy)
	if dirLen == 0 {
		return targets
	}
	r2 := tc.Range * tc.Range
	type candidate struct {
		enemy *Enemy
		dot   int64
	}
	cands := make([]candidate, 0, 8)
	for _, e := range s.enemies {
		if !e.Alive || e == primary || !canHit(tc, e) {
			continue
		}
		ep := s.posAt(e.PathIdx, e.Dist)
		if distSq(ep, Point{X: t.X, Y: t.Y}) > r2 {
			continue
		}
		ex := ep.X - t.X
		ey := ep.Y - t.Y
		dot := ex*dx + ey*dy
		if dot < 0 {
			continue
		}
		cross := ex*dy - ey*dx
		if abs64(cross) <= tc.SplashRadius*dirLen {
			cands = append(cands, candidate{enemy: e, dot: dot})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].dot != cands[j].dot {
			return cands[i].dot < cands[j].dot
		}
		return cands[i].enemy.ID < cands[j].enemy.ID
	})
	for _, c := range cands {
		if tc.MaxTargets > 0 && len(targets) >= int(tc.MaxTargets) {
			break
		}
		targets = append(targets, c.enemy)
	}
	return targets
}

// selectChainTargets 从主目标开始，每次跳到 SplashRadius 内最近的未命中目标。
func (s *Simulation) selectChainTargets(tc TowerConfig, primary *Enemy) []*Enemy {
	total := tc.ChainCount
	if total <= 0 {
		total = tc.MaxTargets
	}
	if total <= 0 {
		total = 1
	}
	targets := []*Enemy{primary}
	if total == 1 || tc.SplashRadius <= 0 {
		return targets
	}
	r2 := tc.SplashRadius * tc.SplashRadius
	prev := primary
	for len(targets) < int(total) {
		prevPos := s.posAt(prev.PathIdx, prev.Dist)
		var next *Enemy
		var nextDist int64
		for _, e := range s.enemies {
			if !e.Alive || e == primary || !canHit(tc, e) {
				continue
			}
			if containsEnemy(targets, e) {
				continue
			}
			d := distSq(s.posAt(e.PathIdx, e.Dist), prevPos)
			if d > r2 {
				continue
			}
			if next == nil || d < nextDist || (d == nextDist && e.ID < next.ID) {
				next, nextDist = e, d
			}
		}
		if next == nil {
			break
		}
		targets = append(targets, next)
		prev = next
	}
	return targets
}

func containsEnemy(list []*Enemy, target *Enemy) bool {
	for _, e := range list {
		if e == target {
			return true
		}
	}
	return false
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// applyTowerHit 对单个目标结算一次塔攻击：减伤 → 护盾 → 扣血/击杀 → 控制效果。
func (s *Simulation) applyTowerHit(e *Enemy, tc TowerConfig, rawDamage int64) {
	dmg := mitigate(rawDamage, tc.DamageType, e)
	if e.Shield > 0 && dmg > 0 {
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
			s.killEnemy(e)
		}
	}
	if !e.Alive {
		return
	}
	if tc.SlowPercent > 0 && tc.SlowTicks > 0 && !e.ImmuneToSlow {
		if e.SlowRemaining <= 0 || tc.SlowPercent >= e.SlowPercent {
			e.SlowPercent = tc.SlowPercent
			e.SlowRemaining = tc.SlowTicks
		}
	}
	if tc.StunTicks > 0 && tc.StunTicks > e.StunRemaining {
		e.StunRemaining = tc.StunTicks
	}
}

// applySkillDamage 对单个目标结算一次技能真实伤害（无视抗性，护盾优先吸收）。
func (s *Simulation) applySkillDamage(e *Enemy, dmg int64) {
	if dmg <= 0 || !e.Alive {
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
			s.killEnemy(e)
		}
	}
}

// killEnemy 处理敌人死亡：计数/奖励、按配置分裂子代并结算波次存活数。
func (s *Simulation) killEnemy(e *Enemy) {
	if !e.Alive {
		return
	}
	e.Alive = false
	s.killed++
	s.gold += e.Reward
	if e.SplitEnemyID > 0 && e.SplitCount > 0 {
		if sc, ok := s.cfg.findEnemy(e.SplitEnemyID); ok {
			// 子代继承父代的路径、位置与波次归属，属性使用子代配置的基础值；
			// 先增加波次存活数再登记父代移除，避免波次奖励提前发放。
			for i := int32(0); i < e.SplitCount; i++ {
				child := s.newEnemy(sc, e.PathIdx, e.Dist, e.WaveIdx, 0, 0, 0, 0)
				s.enemies = append(s.enemies, child)
				if e.WaveIdx >= 0 && int(e.WaveIdx) < len(s.waves) {
					s.waves[e.WaveIdx].alive++
				}
			}
		}
	}
	s.onEnemyRemoved(e)
}
