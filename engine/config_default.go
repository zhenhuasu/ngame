package engine

// DefaultStage 返回内置示例关卡，供骨架跑通与单元测试使用。
// 正式环境下关卡配置由 config 服务从 MySQL 下发。
func DefaultStage() Config {
	return Config{
		Version:   1,
		StageID:   1,
		TickMS:    100,
		MaxTick:   3000,
		BaseHP:    1000,
		StartGold: 500,
		Path: []Point{
			{X: 0, Y: 500 * Scale},
			{X: 2000 * Scale, Y: 500 * Scale},
			{X: 2000 * Scale, Y: 1500 * Scale},
			{X: 0, Y: 1500 * Scale},
		},
		Slots: []Point{
			{X: 500 * Scale, Y: 300 * Scale},
			{X: 1000 * Scale, Y: 300 * Scale},
			{X: 1500 * Scale, Y: 300 * Scale},
			{X: 500 * Scale, Y: 1200 * Scale},
			{X: 1200 * Scale, Y: 1200 * Scale},
		},
		Towers: []TowerConfig{
			{ID: 1, Cost: 100, Range: 400 * Scale, Damage: 50, IntervalTicks: 10, UpgradeCost: 50, MaxLevel: 3},
		},
		Enemies: []EnemyConfig{
			{ID: 1, HP: 100, Speed: 20 * Scale, Reward: 10, Damage: 10},
		},
		Waves: []WaveConfig{
			{StartTick: 0, EnemyID: 1, Count: 5, IntervalTicks: 10},
			{StartTick: 100, EnemyID: 1, Count: 5, IntervalTicks: 10},
			{StartTick: 200, EnemyID: 1, Count: 5, IntervalTicks: 10},
		},
	}
}
