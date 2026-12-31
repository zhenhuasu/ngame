package engine

// Result 是一局战斗的结算结果。字段全部为基本类型，可直接用 == 比较，
// 因此服务端重放后能逐项与客户端声称的结果比对。
type Result struct {
	Won    bool  `json:"won"`
	Stars  int32 `json:"stars"`
	Killed int32 `json:"killed"`
	Leaked int32 `json:"leaked"`
	BaseHP int64 `json:"base_hp"` // 结束时基地剩余血量
	Ticks  int32 `json:"ticks"`   // 实际结束 tick
	Gold   int64 `json:"gold"`    // 结束时剩余金币

	// 以下字段仅竞技场模式使用；旧模式保持零值，不影响 == 比对与旧回放。
	DestroyedTowers int32 `json:"destroyed_towers,omitempty"` // 被摧毁的防守塔数量
	DefenseBaseHP   int64 `json:"defense_base_hp,omitempty"`  // 防守基地剩余血量
}

// Verify 用同一 seed、配置与操作序列重放，并与客户端声称的结果比对。
// 返回服务端重放得到的真实结果以及是否一致。
func Verify(seed uint64, cfg Config, actions []Action, claimed Result) (Result, bool) {
	got := Run(seed, cfg, actions)
	return got, got == claimed
}
