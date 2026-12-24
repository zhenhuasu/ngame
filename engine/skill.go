package engine

// applySkill 释放主动技能：校验冷却与金币，扣费后结算范围伤害/冰冻/基地修复。
//
// 目标解析规则：
//   - point（空值）：以 Action.TargetX/TargetY 为圆心；
//   - slot：以 Action.SlotID 对应建造点为圆心（越界直接忽略且不扣费）；
//   - self：作用于全场存活敌人（忽略半径与坐标）并修复基地。
//
// 受影响敌人先按当前切片顺序快照，再依次结算；技能造成的分裂子代不会在本次技能中再被命中。
func (s *Simulation) applySkill(a Action) {
	idx, ok := s.skillIndex[a.Param]
	if !ok {
		return
	}
	sk := s.cfg.Skills[idx]
	if s.tick < s.skillReady[idx] {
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
		// 自施法技能不需要目标坐标
	default:
		center = Point{X: a.TargetX, Y: a.TargetY}
	}
	if sk.GoldCost > 0 && s.gold < sk.GoldCost {
		return
	}
	if sk.GoldCost > 0 {
		s.gold -= sk.GoldCost
	}
	s.skillReady[idx] = s.tick + sk.CooldownTicks
	if sk.BaseHeal > 0 {
		s.baseHP += sk.BaseHeal
		if s.baseHP > s.cfg.BaseHP {
			s.baseHP = s.cfg.BaseHP
		}
	}
	if sk.Damage <= 0 && sk.FreezeTicks <= 0 {
		return
	}
	targets := make([]*Enemy, 0, 8)
	var r2 int64
	if mode != SkillTargetSelf && sk.Radius > 0 {
		r2 = sk.Radius * sk.Radius
	}
	for _, e := range s.enemies {
		if !e.Alive {
			continue
		}
		if mode == SkillTargetSelf {
			targets = append(targets, e)
			continue
		}
		if sk.Radius <= 0 {
			continue
		}
		if distSq(s.posAt(e.PathIdx, e.Dist), center) <= r2 {
			targets = append(targets, e)
		}
	}
	for _, e := range targets {
		if !e.Alive {
			continue
		}
		if sk.Damage > 0 {
			s.applySkillDamage(e, sk.Damage)
		}
		if e.Alive && sk.FreezeTicks > 0 && !e.ImmuneToSlow && sk.FreezeTicks > e.FreezeRemain {
			e.FreezeRemain = sk.FreezeTicks
		}
	}
}
