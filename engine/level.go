package engine

// TowerGrowth 描述单个防御塔的局外等级成长规则。
//
// 成长倍率使用万分比整数（10000 表示 1 倍），避免浮点误差破坏双端确定性重放。
type TowerGrowth struct {
	TowerID                int32
	MaxLevel               int32
	DamageGrowthBP         int64
	RangeGrowthBP          int64
	IntervalReductionTicks int32
}

const bpBase int64 = 10000

// ApplyTowerLevels 根据玩家塔等级生成一份有效关卡配置。
//
// 不修改传入的 cfg（避免共享缓存被污染），仅复制 Towers 并应用等级成长；
// 未在 levels 中的塔按 1 级处理，未配置成长的塔保持原属性，兼容旧关卡配置。
// 客户端与服务端必须用同一份有效配置重放，因此成长公式只依赖整数运算。
func ApplyTowerLevels(cfg Config, growths []TowerGrowth, levels map[int32]int32) Config {
	out := cfg
	out.Towers = make([]TowerConfig, len(cfg.Towers))
	copy(out.Towers, cfg.Towers)
	if len(levels) == 0 && len(growths) == 0 {
		return out
	}
	growthByID := make(map[int32]TowerGrowth, len(growths))
	for _, g := range growths {
		growthByID[g.TowerID] = g
	}
	for i := range out.Towers {
		t := &out.Towers[i]
		level := int32(1)
		if lv, ok := levels[t.ID]; ok && lv > 1 {
			level = lv
		}
		g, ok := growthByID[t.ID]
		if !ok {
			continue
		}
		if g.MaxLevel > 0 && level > g.MaxLevel {
			level = g.MaxLevel
		}
		steps := int64(level - 1)
		if g.DamageGrowthBP > 0 {
			t.Damage = scaleBP(t.Damage, bpBase+steps*g.DamageGrowthBP)
			if t.Damage < 1 {
				t.Damage = 1
			}
		}
		if g.RangeGrowthBP > 0 {
			t.Range = scaleBP(t.Range, bpBase+steps*g.RangeGrowthBP)
			if t.Range < 1 {
				t.Range = 1
			}
		}
		if g.IntervalReductionTicks > 0 {
			t.IntervalTicks -= int32(steps) * g.IntervalReductionTicks
			if t.IntervalTicks < 1 {
				t.IntervalTicks = 1
			}
		}
	}
	return out
}

// scaleBP 按万分比倍率缩放属性值，使用整数除法向零截断，保证跨平台一致。
func scaleBP(value, multiplierBP int64) int64 {
	if value <= 0 || multiplierBP <= 0 {
		return value
	}
	return value * multiplierBP / bpBase
}
