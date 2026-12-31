// Package engine 实现塔防战斗的确定性模拟。
//
// 该包被客户端与服务端共同引用：客户端用它本地模拟，服务端用它在结算时重放校验。
// 为保证双端逐 tick 一致，引擎必须满足以下铁律：
//   - 只依赖 Go 标准库，不触碰网络/时间/数据库/全局状态；
//   - 使用定点整数运算，避免浮点跨平台差异；
//   - 随机数只来自 seed 派生的确定性序列；
//   - 所有实体按切片索引顺序处理，禁止依赖 map 遍历顺序参与逻辑。
package engine

// Point 为定点坐标，缩放因子 Scale。使用定点而非浮点，保证跨平台确定性。
type Point struct {
	X int64 `json:"x"`
	Y int64 `json:"y"`
}

// Scale 是定点坐标的缩放因子：1 个逻辑单位 = Scale 个定点值。
const Scale int64 = 1000

// 伤害类型。空值按 physical 处理，保持阶段一旧配置行为。
const (
	DamageTypePhysical = "physical"
	DamageTypeMagic    = "magic"
	DamageTypeTrue     = "true"
)

// 攻击模式。空值按 single 处理，保持阶段一旧配置行为。
const (
	AttackModeSingle = "single"
	AttackModeAOE    = "aoe"
	AttackModeChain  = "chain"
	AttackModePierce = "pierce"
)

// 关卡模式。空值按 normal 处理。
const (
	ModeNormal    = "normal"
	ModeEndless   = "endless"
	ModeChallenge = "challenge"
	ModeArena     = "arena"
)

// 技能目标模式。空值按 point 处理。
const (
	SkillTargetPoint = "point"
	SkillTargetSlot  = "slot"
	SkillTargetSelf  = "self"
)

// 引擎规则版本。
//
// 版本 1 为阶段一旧规则；版本 2 引入阶段二机制（多攻击模式/护甲护盾/技能/多路径/无尽）。
// 由于所有新字段零值均退化为旧行为，旧配置无需升级版本也能得到完全一致的回放结果；
// 新配置启用新机制时应显式设置 EngineVersion=2，战斗态与结算记录会保存该版本号便于审计。
const (
	EngineVersionLegacy    int32 = 1
	EngineVersionMechanics int32 = 2
	CurrentEngineVersion         = EngineVersionMechanics
)

// TowerConfig 描述一种防御塔。
type TowerConfig struct {
	ID            int32 `json:"id"`
	Cost          int64 `json:"cost"`           // 建造花费
	Range         int64 `json:"range"`          // 攻击半径（定点）
	Damage        int64 `json:"damage"`         // 每级基础伤害
	IntervalTicks int32 `json:"interval_ticks"` // 攻击间隔（tick）
	UpgradeCost   int64 `json:"upgrade_cost"`   // 每级升级花费
	MaxLevel      int32 `json:"max_level"`

	// DamageType 为空或 physical 时受护甲减免，magic 受魔抗减免，true 无视抗性。
	DamageType string `json:"damage_type,omitempty"`
	// AttackMode 为空或 single 时仅攻击主目标；aoe/chain/pierce 的命中规则见 combat.go。
	AttackMode string `json:"attack_mode,omitempty"`
	// SplashRadius 含义随 AttackMode 变化：aoe 为爆炸半径，chain 为弹射搜索半径，
	// pierce 为直线走廊的半宽。0 表示不产生额外目标。
	SplashRadius int64 `json:"splash_radius,omitempty"`
	// ChainCount 为连锁总命中数（含首个目标）；<=0 时回退 MaxTargets，仍 <=0 仅命中主目标。
	ChainCount int32 `json:"chain_count,omitempty"`
	// MaxTargets 为单次攻击最多命中目标数；0 表示不额外限制（仅对 aoe/pierce 生效）。
	MaxTargets int32 `json:"max_targets,omitempty"`
	// SlowPercent 为减速百分比（0-100），SlowTicks 为持续 tick；多个减速取更强效果覆盖。
	SlowPercent int32 `json:"slow_percent,omitempty"`
	SlowTicks   int32 `json:"slow_ticks,omitempty"`
	// StunTicks 为命中后眩晕 tick 数（不移动但仍可被攻击）。
	StunTicks int32 `json:"stun_ticks,omitempty"`
	// CritChanceBP 为暴击概率万分比（0-10000）；CritMultiplierBP 为暴击伤害倍率万分比，
	// <=0 时默认 15000（1.5 倍）。暴击判定只使用 seed 派生的确定性随机源。
	CritChanceBP     int32 `json:"crit_chance_bp,omitempty"`
	CritMultiplierBP int64 `json:"crit_multiplier_bp,omitempty"`
	// CanTargetAir 为 true 时才能选中飞行敌人。
	CanTargetAir bool `json:"can_target_air,omitempty"`
}

// EnemyConfig 描述一种敌人。
type EnemyConfig struct {
	ID     int32 `json:"id"`
	HP     int64 `json:"hp"`
	Speed  int64 `json:"speed"`  // 每 tick 沿路径移动的定点距离
	Reward int64 `json:"reward"` // 击杀奖励金币
	Damage int64 `json:"damage"` // 到达基地造成的伤害

	// Armor / MagicResist 为万分比减伤系数：实际伤害 = 伤害 * 10000 / (10000 + 抗性)，最低 1。
	Armor       int64 `json:"armor,omitempty"`
	MagicResist int64 `json:"magic_resist,omitempty"`
	// Shield 为出生时护盾值，先于生命值吸收伤害（受抗性减免后的伤害）。
	Shield int64 `json:"shield,omitempty"`
	// Flying 为飞行单位，仅能被 CanTargetAir=true 的塔选中。
	Flying bool `json:"flying,omitempty"`
	// Boss 为 Boss 标记（当前仅作配置语义，不改变数值；可供后续结算/展示使用）。
	Boss bool `json:"boss,omitempty"`
	// SplitEnemyID / SplitCount 描述被击杀时分裂出的敌人种类与数量（原地同路径同进度）。
	SplitEnemyID int32 `json:"split_enemy_id,omitempty"`
	SplitCount   int32 `json:"split_count,omitempty"`
	// HealPerTick 为每 tick 回复生命值（不超过最大生命）。
	HealPerTick int64 `json:"heal_per_tick,omitempty"`
	// ImmuneToSlow 免疫减速与冰冻（不影响眩晕）。
	ImmuneToSlow bool `json:"immune_to_slow,omitempty"`
	// EnragePercent 为狂暴触发血量百分比（1-100）：生命首次降到该比例及以下后永久狂暴，
	// 移动速度提升 50%。0 表示不触发。
	EnragePercent int32 `json:"enrage_percent,omitempty"`
}

// WaveConfig 描述一波刷怪。
type WaveConfig struct {
	StartTick     int32 `json:"start_tick"`     // 第一个敌人的生成 tick
	EnemyID       int32 `json:"enemy_id"`       // 敌人类型
	Count         int32 `json:"count"`          // 数量
	IntervalTicks int32 `json:"interval_ticks"` // 生成间隔

	// Name 为波次展示名；IsBoss 标记 Boss 波。
	Name   string `json:"name,omitempty"`
	IsBoss bool   `json:"is_boss,omitempty"`
	// RewardGold 为该波所有敌人（含分裂子代）被击杀或漏掉后一次性发放的金币。
	RewardGold int64 `json:"reward_gold,omitempty"`
	// PathIndex 指定该波敌人行走的路径下标（对应 Config.Paths / 兼容 Config.Path）。
	PathIndex int32 `json:"path_index,omitempty"`
	// EarlyCallReward 为提前召唤奖励基数：提前 N tick 召唤获得
	// EarlyCallReward * 剩余 tick / StartTick 的金币，每波仅可提前召唤一次。
	EarlyCallReward int64 `json:"early_call_reward,omitempty"`
}

// SkillConfig 描述一个主动技能（全局冷却，一局内每个技能单独计算）。
type SkillConfig struct {
	ID            int32  `json:"id"`
	Name          string `json:"name,omitempty"`
	GoldCost      int64  `json:"gold_cost,omitempty"`
	CooldownTicks int32  `json:"cooldown_ticks,omitempty"`
	// Damage 为真实伤害（无视护甲/魔抗，仍先由护盾吸收）。
	Damage      int64 `json:"damage,omitempty"`
	Radius      int64 `json:"radius,omitempty"`
	FreezeTicks int32 `json:"freeze_ticks,omitempty"`
	// TargetMode 为空/point 时以 Action.TargetX/Y 为圆心；slot 以 Action.SlotID 对应建造点为圆心；
	// self 时效果作用于基地与全场敌人（忽略坐标与半径）。
	TargetMode string `json:"target_mode,omitempty"`
	// BaseHeal 为修复基地的固定血量（不超过最大基地血量）。
	BaseHeal int64 `json:"base_heal,omitempty"`
}

// Config 是一张关卡的完整配置。服务端下发、客户端与服务端共同使用。
type Config struct {
	Version       int           `json:"version"`
	EngineVersion int32         `json:"engine_version,omitempty"`
	Mode          string        `json:"mode,omitempty"`
	StageID       int32         `json:"stage_id"`
	TickMS        int32         `json:"tick_ms"` // 单个逻辑 tick 对应的真实毫秒数
	MaxTick       int32         `json:"max_tick"`
	BaseHP        int64         `json:"base_hp"`
	StartGold     int64         `json:"start_gold"`
	Path          []Point       `json:"path"`            // 旧版单路径，Paths 为空时生效
	Paths         [][]Point     `json:"paths,omitempty"` // 多路径（阶段二），非空时覆盖 Path
	Slots         []Point       `json:"slots"`           // 可建造点
	Towers        []TowerConfig `json:"towers"`
	Enemies       []EnemyConfig `json:"enemies"`
	Waves         []WaveConfig  `json:"waves"`
	Skills        []SkillConfig `json:"skills,omitempty"`
	// Arena 是异步竞技场附加配置，仅 Mode=arena 时生效；零值保持旧模式不变。
	Arena *ArenaConfig `json:"arena,omitempty"`

	// 无尽模式参数：波次由 seed、波次号与成长系数确定性生成，零值使用默认值。
	EndlessBaseCount          int32 `json:"endless_base_count,omitempty"`
	EndlessCountGrowth        int32 `json:"endless_count_growth,omitempty"`
	EndlessWaveIntervalTicks  int32 `json:"endless_wave_interval_ticks,omitempty"`
	EndlessSpawnIntervalTicks int32 `json:"endless_spawn_interval_ticks,omitempty"`
	EndlessHPGrowthBP         int64 `json:"endless_hp_growth_bp,omitempty"`
	EndlessSpeedGrowthBP      int64 `json:"endless_speed_growth_bp,omitempty"`
	EndlessRewardGrowthBP     int64 `json:"endless_reward_growth_bp,omitempty"`
	EndlessDamageGrowthBP     int64 `json:"endless_damage_growth_bp,omitempty"`
}

// NormalizeEngineVersion 将零值/非法低版本归一为 1，供战斗态与结算记录统一存储。
func NormalizeEngineVersion(v int32) int32 {
	if v <= 0 {
		return EngineVersionLegacy
	}
	return v
}

// effectivePaths 返回实际生效的路径列表：兼容旧配置 Path 与阶段二 Paths。
func (c *Config) effectivePaths() [][]Point {
	if len(c.Paths) > 0 {
		return c.Paths
	}
	if len(c.Path) > 0 {
		return [][]Point{c.Path}
	}
	return nil
}

// findTower 返回指定塔配置。
func (c *Config) findTower(id int32) (TowerConfig, bool) {
	for _, t := range c.Towers {
		if t.ID == id {
			return t, true
		}
	}
	return TowerConfig{}, false
}

// findEnemy 返回指定敌人配置。
func (c *Config) findEnemy(id int32) (EnemyConfig, bool) {
	for _, e := range c.Enemies {
		if e.ID == id {
			return e, true
		}
	}
	return EnemyConfig{}, false
}
