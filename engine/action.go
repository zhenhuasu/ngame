package engine

// 操作类型。客户端把这些操作按 tick 记录，结算时上报；服务端据此重放。
const (
	ActionBuild    int32 = 1 // 在建造点造塔，Param 为塔配置 ID
	ActionUpgrade  int32 = 2 // 升级建造点上的塔
	ActionSell     int32 = 3 // 出售建造点上的塔
	ActionSkill    int32 = 4 // 释放主动技能：Param 为技能 ID，目标由 SlotID/TargetX/TargetY 指定
	ActionCallWave int32 = 5 // 提前召唤未开始的波次：Param 为波次下标（0 起）
	ActionDeploy   int32 = 6 // 竞技场部署进攻兵种：Param 为兵种 ID，SlotID 为路径下标
)

// Action 是玩家的一次操作。Tick 表示在第几个逻辑 tick 执行。
//
// TargetX/TargetY 为技能指向类技能的定点目标坐标；阶段一旧操作不填这两个字段
// （JSON 省略/为 0），不影响旧操作序列的重放结果与哈希。
type Action struct {
	Tick    int32 `json:"tick"`
	Type    int32 `json:"type"`
	SlotID  int32 `json:"slot_id"`
	Param   int32 `json:"param"`
	TargetX int64 `json:"target_x,omitempty"`
	TargetY int64 `json:"target_y,omitempty"`
}

// Valid 判断操作类型是否合法。
func (a Action) Valid() bool {
	switch a.Type {
	case ActionBuild, ActionUpgrade, ActionSell, ActionSkill, ActionCallWave, ActionDeploy:
		return true
	default:
		return false
	}
}

// ValidateActions 做结算前的轻量校验：tick 非递减、类型合法、tick 在范围内。
// 真正的资源/位置约束由引擎重放时自然校验。
func ValidateActions(actions []Action, maxTick int32) error {
	var last int32
	for i, a := range actions {
		if !a.Valid() {
			return &ActionError{Index: i, Reason: "invalid action type"}
		}
		if a.Tick < 0 || a.Tick > maxTick {
			return &ActionError{Index: i, Reason: "tick out of range"}
		}
		if i > 0 && a.Tick < last {
			return &ActionError{Index: i, Reason: "actions must be ordered by tick"}
		}
		// 轻量参数校验用于尽早拒绝明显非法操作；资源与目标范围仍由重放校验。
		switch a.Type {
		case ActionSkill:
			if a.Param <= 0 {
				return &ActionError{Index: i, Reason: "invalid skill id"}
			}
		case ActionCallWave:
			if a.Param < 0 {
				return &ActionError{Index: i, Reason: "invalid wave index"}
			}
		case ActionDeploy:
			if a.Param <= 0 {
				return &ActionError{Index: i, Reason: "invalid unit id"}
			}
			if a.SlotID < 0 {
				return &ActionError{Index: i, Reason: "invalid path index"}
			}
		}
		last = a.Tick
	}
	return nil
}

// ActionError 描述操作序列校验失败的位置与原因。
type ActionError struct {
	Index  int
	Reason string
}

func (e *ActionError) Error() string {
	return "engine: invalid action at index " + itoa(e.Index) + ": " + e.Reason
}

// itoa 避免引入 strconv 之外的多余依赖（strconv 本身也在标准库，这里仅为零分配小工具）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
