// Package risk 定义风控事件类型与抽样工具。
//
// 事件契约放在基础库中，battle 产生事件、管理端查询与后续风控服务共用同一组常量，
// 避免字符串散落导致统计口径不一致。
package risk

import (
	"hash/fnv"
)

// 风控事件类型。
const (
	EventResultMismatch  = "result_mismatch"  // 重放结果与上报不一致
	EventTimeWindow      = "time_window"      // 结算耗时超出允许窗口
	EventDuplicateSettle = "duplicate_settle" // 重复结算已完成的战斗
	EventRuleReject      = "rule_reject"      // 规则校验未通过（非重放模式）
	EventRateAbnormal    = "rate_abnormal"    // 请求频率异常
)

// 事件严重级别。
const (
	SeverityInfo = "info"
	SeverityWarn = "warn"
	SeverityHigh = "high"
)

// Sampled 按 battleID 的稳定哈希做均匀抽样，rate 取值 [0,1]。
//
// 使用确定性哈希而非随机数：同一场战斗无论重试多少次结论一致，
// 也便于复现问题；批次间分布近似均匀。
func Sampled(battleID string, rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(battleID))
	return float64(h.Sum64()%10000) < rate*10000
}
