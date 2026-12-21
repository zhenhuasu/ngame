// Package engine 实现塔防战斗的确定性模拟。
//
// 该包被客户端与服务端共同引用：客户端用它本地模拟，服务端用它在结算时重放校验。
// 为保证双端逐 tick 一致，引擎必须满足以下铁律：
//   - 只依赖 Go 标准库，不触碰网络/时间/数据库/全局状态；
//   - 使用定点整数运算，避免浮点跨平台差异；
//   - 随机数只来自 seed 派生的确定性序列；
//   - 所有实体按切片索引顺序处理，禁止依赖 map 遍历顺序参与逻辑。
package engine

import "fmt"

// Point 为定点坐标，缩放因子 Scale。使用定点而非浮点，保证跨平台确定性。
type Point struct {
	X int64 `json:"x"`
	Y int64 `json:"y"`
}

// Scale 是定点坐标的缩放因子：1 个逻辑单位 = Scale 个定点值。
const Scale int64 = 1000

// TowerConfig 描述一种防御塔。
type TowerConfig struct {
	ID            int32 `json:"id"`
	Cost          int64 `json:"cost"`           // 建造花费
	Range         int64 `json:"range"`          // 攻击半径（定点）
	Damage        int64 `json:"damage"`         // 每级基础伤害
	IntervalTicks int32 `json:"interval_ticks"` // 攻击间隔（tick）
	UpgradeCost   int64 `json:"upgrade_cost"`   // 每级升级花费
	MaxLevel      int32 `json:"max_level"`
}

// EnemyConfig 描述一种敌人。
type EnemyConfig struct {
	ID     int32 `json:"id"`
	HP     int64 `json:"hp"`
	Speed  int64 `json:"speed"`  // 每 tick 沿路径移动的定点距离
	Reward int64 `json:"reward"` // 击杀奖励金币
	Damage int64 `json:"damage"` // 到达基地造成的伤害
}

// WaveConfig 描述一波刷怪。
type WaveConfig struct {
	StartTick     int32 `json:"start_tick"`     // 第一个敌人的生成 tick
	EnemyID       int32 `json:"enemy_id"`       // 敌人类型
	Count         int32 `json:"count"`          // 数量
	IntervalTicks int32 `json:"interval_ticks"` // 生成间隔
}

// Config 是一张关卡的完整配置。服务端下发、客户端与服务端共同使用。
type Config struct {
	Version   int           `json:"version"`
	StageID   int32         `json:"stage_id"`
	TickMS    int32         `json:"tick_ms"` // 单个逻辑 tick 对应的真实毫秒数
	MaxTick   int32         `json:"max_tick"`
	BaseHP    int64         `json:"base_hp"`
	StartGold int64         `json:"start_gold"`
	Path      []Point       `json:"path"`  // 敌人行进路径，至少 2 个点
	Slots     []Point       `json:"slots"` // 可建造点
	Towers    []TowerConfig `json:"towers"`
	Enemies   []EnemyConfig `json:"enemies"`
	Waves     []WaveConfig  `json:"waves"`
}

// Validate 校验配置的完整性，避免引擎在非法配置下产生未定义行为。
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
	if len(c.Path) < 2 {
		return fmt.Errorf("engine: path requires at least 2 points")
	}
	if len(c.Waves) == 0 {
		return fmt.Errorf("engine: waves must not be empty")
	}
	towerIDs := make(map[int32]struct{}, len(c.Towers))
	for _, t := range c.Towers {
		if t.IntervalTicks <= 0 {
			return fmt.Errorf("engine: tower %d interval_ticks must be positive", t.ID)
		}
		towerIDs[t.ID] = struct{}{}
	}
	enemyIDs := make(map[int32]struct{}, len(c.Enemies))
	for _, e := range c.Enemies {
		if e.Speed <= 0 {
			return fmt.Errorf("engine: enemy %d speed must be positive", e.ID)
		}
		enemyIDs[e.ID] = struct{}{}
	}
	for _, w := range c.Waves {
		if _, ok := enemyIDs[w.EnemyID]; !ok {
			return fmt.Errorf("engine: wave references unknown enemy %d", w.EnemyID)
		}
		if w.Count < 0 || w.IntervalTicks < 0 {
			return fmt.Errorf("engine: wave has negative count/interval")
		}
	}
	_ = towerIDs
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
