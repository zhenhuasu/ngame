package engine

import (
	"fmt"
	"strings"
)

// 归一化辅助函数：运行时与校验共用同一套默认值，避免配置省略字段时双端理解不一致。
func normalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "":
		return ModeNormal
	case ModeEndless:
		return ModeEndless
	case ModeChallenge:
		return ModeChallenge
	case ModeArena:
		return ModeArena
	default:
		return ModeNormal
	}
}

func normalizeDamageType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", DamageTypePhysical:
		return DamageTypePhysical
	case DamageTypeMagic:
		return DamageTypeMagic
	case DamageTypeTrue:
		return DamageTypeTrue
	default:
		return DamageTypePhysical
	}
}

func normalizeAttackMode(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "", AttackModeSingle:
		return AttackModeSingle
	case AttackModeAOE:
		return AttackModeAOE
	case AttackModeChain:
		return AttackModeChain
	case AttackModePierce:
		return AttackModePierce
	default:
		return AttackModeSingle
	}
}

func normalizeSkillTarget(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", SkillTargetPoint:
		return SkillTargetPoint
	case SkillTargetSlot:
		return SkillTargetSlot
	case SkillTargetSelf:
		return SkillTargetSelf
	default:
		return SkillTargetPoint
	}
}

// Validate 校验配置的完整性，避免引擎在非法配置下产生未定义行为。
//
// 所有阶段二新增字段的零值均保持阶段一行为，因此旧关卡配置无需改动即可通过校验；
// 非零的新字段会做取值范围/引用完整性检查（如分裂敌人必须存在且不能形成环）。
func (c *Config) Validate() error {
	if c.TickMS <= 0 {
		return fmt.Errorf("engine: tick_ms must be positive")
	}
	if c.MaxTick <= 0 {
		return fmt.Errorf("engine: max_tick must be positive")
	}
	if c.BaseHP <= 0 {
		return fmt.Errorf("engine: base_hp must be positive")
	}
	if c.EngineVersion < 0 || c.EngineVersion > CurrentEngineVersion {
		return fmt.Errorf("engine: unsupported engine_version %d", c.EngineVersion)
	}
	mode := strings.ToLower(strings.TrimSpace(c.Mode))
	if mode != "" && mode != ModeNormal && mode != ModeEndless && mode != ModeChallenge && mode != ModeArena {
		return fmt.Errorf("engine: unsupported mode %q", c.Mode)
	}
	if mode == "" {
		mode = ModeNormal
	}

	paths := c.effectivePaths()
	if len(paths) == 0 {
		return fmt.Errorf("engine: path requires at least 2 points")
	}
	for pi, path := range paths {
		if len(path) < 2 {
			return fmt.Errorf("engine: path %d requires at least 2 points", pi)
		}
	}

	towerIDs := make(map[int32]struct{}, len(c.Towers))
	for _, t := range c.Towers {
		if t.IntervalTicks <= 0 {
			return fmt.Errorf("engine: tower %d interval_ticks must be positive", t.ID)
		}
		if _, dup := towerIDs[t.ID]; dup {
			return fmt.Errorf("engine: duplicate tower id %d", t.ID)
		}
		towerIDs[t.ID] = struct{}{}
		dt := strings.ToLower(strings.TrimSpace(t.DamageType))
		if dt != "" && dt != DamageTypePhysical && dt != DamageTypeMagic && dt != DamageTypeTrue {
			return fmt.Errorf("engine: tower %d unsupported damage_type %q", t.ID, t.DamageType)
		}
		am := strings.ToLower(strings.TrimSpace(t.AttackMode))
		if am != "" && am != AttackModeSingle && am != AttackModeAOE && am != AttackModeChain && am != AttackModePierce {
			return fmt.Errorf("engine: tower %d unsupported attack_mode %q", t.ID, t.AttackMode)
		}
		if t.SplashRadius < 0 || t.ChainCount < 0 || t.MaxTargets < 0 {
			return fmt.Errorf("engine: tower %d has negative attack param", t.ID)
		}
		if t.SlowPercent < 0 || t.SlowPercent > 100 {
			return fmt.Errorf("engine: tower %d slow_percent out of range", t.ID)
		}
		if t.SlowTicks < 0 || t.StunTicks < 0 {
			return fmt.Errorf("engine: tower %d has negative control ticks", t.ID)
		}
		if t.CritChanceBP < 0 || t.CritChanceBP > 10000 {
			return fmt.Errorf("engine: tower %d crit_chance_bp out of range", t.ID)
		}
		if t.CritMultiplierBP < 0 {
			return fmt.Errorf("engine: tower %d crit_multiplier_bp must not be negative", t.ID)
		}
	}

	enemyIDs := make(map[int32]EnemyConfig, len(c.Enemies))
	for _, e := range c.Enemies {
		if e.Speed <= 0 {
			return fmt.Errorf("engine: enemy %d speed must be positive", e.ID)
		}
		if e.HP < 0 || e.Armor < 0 || e.MagicResist < 0 || e.Shield < 0 || e.HealPerTick < 0 {
			return fmt.Errorf("engine: enemy %d has negative stat", e.ID)
		}
		if _, dup := enemyIDs[e.ID]; dup {
			return fmt.Errorf("engine: duplicate enemy id %d", e.ID)
		}
		if e.SplitCount < 0 || e.SplitEnemyID < 0 {
			return fmt.Errorf("engine: enemy %d has negative split param", e.ID)
		}
		if e.SplitCount > 0 && e.SplitEnemyID == 0 {
			return fmt.Errorf("engine: enemy %d split_count requires split_enemy_id", e.ID)
		}
		if e.SplitCount == 0 && e.SplitEnemyID != 0 {
			return fmt.Errorf("engine: enemy %d split_enemy_id requires split_count", e.ID)
		}
		if e.EnragePercent < 0 || e.EnragePercent > 100 {
			return fmt.Errorf("engine: enemy %d enrage_percent out of range", e.ID)
		}
		enemyIDs[e.ID] = e
	}
	// 分裂引用完整性 + 环检测：若 A 分裂出 B 且 B 又能分裂回 A，击杀会无限增殖。
	for _, e := range c.Enemies {
		if e.SplitCount > 0 {
			if _, ok := enemyIDs[e.SplitEnemyID]; !ok {
				return fmt.Errorf("engine: enemy %d split references unknown enemy %d", e.ID, e.SplitEnemyID)
			}
		}
	}
	splitState := make(map[int32]uint8, len(c.Enemies))
	const (
		// 分裂链深度与单只敌人展开总数上限：防止恶意/误配的深层分裂导致击杀时
		// 实体数量指数膨胀，拖垮双端模拟内存与 CPU。
		maxSplitDepth       = 8
		maxSplitDescendants = 4096
	)
	var splitTree func(id int32, depth int) (bool, int64)
	splitTree = func(id int32, depth int) (bool, int64) {
		if depth > maxSplitDepth {
			return false, 0
		}
		e, ok := enemyIDs[id]
		if !ok {
			return false, 0
		}
		total := int64(1)
		if e.SplitCount > 0 && e.SplitEnemyID > 0 {
			ok2, childTotal := splitTree(e.SplitEnemyID, depth+1)
			if !ok2 {
				return false, 0
			}
			if int64(e.SplitCount) > maxSplitDescendants {
				return false, 0
			}
			sub := int64(e.SplitCount) * childTotal
			if sub > maxSplitDescendants-total {
				return false, 0
			}
			total += sub
		}
		return true, total
	}
	for _, e := range c.Enemies {
		// cycle detection：若 A 分裂出 B 且 B 又能分裂回 A，击杀会无限增殖。
		var detectCycle func(id int32) bool
		detectCycle = func(id int32) bool {
			switch splitState[id] {
			case 1:
				return true
			case 2:
				return false
			}
			splitState[id] = 1
			cur := enemyIDs[id]
			if cur.SplitCount > 0 && detectCycle(cur.SplitEnemyID) {
				return true
			}
			splitState[id] = 2
			return false
		}
		if detectCycle(e.ID) {
			return fmt.Errorf("engine: split reference cycle detected at enemy %d", e.ID)
		}
		if e.SplitCount > 0 {
			if ok, _ := splitTree(e.ID, 0); !ok {
				return fmt.Errorf("engine: enemy %d split tree exceeds limit (depth<=%d, descendants<=%d)",
					e.ID, maxSplitDepth, maxSplitDescendants)
			}
		}
	}

	skillIDs := make(map[int32]struct{}, len(c.Skills))
	for _, sk := range c.Skills {
		if sk.ID <= 0 {
			return fmt.Errorf("engine: skill id must be positive")
		}
		if _, dup := skillIDs[sk.ID]; dup {
			return fmt.Errorf("engine: duplicate skill id %d", sk.ID)
		}
		skillIDs[sk.ID] = struct{}{}
		if sk.GoldCost < 0 || sk.Damage < 0 || sk.Radius < 0 || sk.BaseHeal < 0 {
			return fmt.Errorf("engine: skill %d has negative param", sk.ID)
		}
		if sk.CooldownTicks < 0 || sk.FreezeTicks < 0 {
			return fmt.Errorf("engine: skill %d has negative ticks", sk.ID)
		}
		tm := strings.ToLower(strings.TrimSpace(sk.TargetMode))
		if tm != "" && tm != SkillTargetPoint && tm != SkillTargetSlot && tm != SkillTargetSelf {
			return fmt.Errorf("engine: skill %d unsupported target_mode %q", sk.ID, sk.TargetMode)
		}
	}

	if mode == ModeEndless {
		if len(c.Enemies) == 0 {
			return fmt.Errorf("engine: endless mode requires at least one enemy")
		}
	} else if mode == ModeArena {
		// 竞技场按操作部署兵种，不依赖静态波次；但仍需至少一个可部署兵种，
		// 具体兵种校验在 validateArenaConfig 中完成。
	} else if len(c.Waves) == 0 {
		return fmt.Errorf("engine: waves must not be empty")
	}

	for i, w := range c.Waves {
		if _, ok := enemyIDs[w.EnemyID]; !ok {
			return fmt.Errorf("engine: wave references unknown enemy %d", w.EnemyID)
		}
		if w.Count < 0 || w.IntervalTicks < 0 || w.StartTick < 0 {
			return fmt.Errorf("engine: wave has negative count/interval/start")
		}
		if w.PathIndex < 0 || int(w.PathIndex) >= len(paths) {
			return fmt.Errorf("engine: wave %d path_index out of range", i)
		}
		if w.RewardGold < 0 || w.EarlyCallReward < 0 {
			return fmt.Errorf("engine: wave %d has negative reward", i)
		}
	}
	if mode == ModeArena {
		if err := validateArenaConfig(c); err != nil {
			return err
		}
	}
	if mode == ModeEndless {
		if c.EndlessBaseCount < 0 || c.EndlessCountGrowth < 0 || c.EndlessWaveIntervalTicks < 0 ||
			c.EndlessSpawnIntervalTicks < 0 || c.EndlessHPGrowthBP < 0 || c.EndlessSpeedGrowthBP < 0 ||
			c.EndlessRewardGrowthBP < 0 || c.EndlessDamageGrowthBP < 0 {
			return fmt.Errorf("engine: endless params must not be negative")
		}
	}
	return nil
}
