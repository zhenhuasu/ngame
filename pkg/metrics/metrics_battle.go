package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// BattleSettleTotal 统计战斗结算结果，按校验模式区分。
	BattleSettleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "battle_settle_total",
		Help: "Total battle settlements by verify mode and result.",
	}, []string{"mode", "result"})

	// BattleVerifyDuration 统计服务端重放校验耗时。
	BattleVerifyDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "battle_verify_duration_seconds",
		Help:    "Battle replay verification latency in seconds.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 2},
	})

	// BattleUnlockChecksTotal 统计开局关卡解锁校验结果：
	// ok=已解锁，locked=未解锁拒绝，degraded=player 服务异常时按 fail-open 降级放行。
	BattleUnlockChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "battle_unlock_checks_total",
		Help: "Total battle stage unlock checks by result (ok|locked|degraded).",
	}, []string{"result"})
)
