package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// RankUpdatesTotal 统计排行榜写入结果：
	// ok=成功写入，skipped=未通过校验/不在赛季范围，rejected=异常分数被拒，failed=Redis 异常。
	RankUpdatesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "rank_updates_total",
		Help: "Total rank score updates by result (ok|skipped|rejected|failed).",
	}, []string{"result"})

	// RankSettlementTotal 统计赛季结算任务结果：ok/failed。
	// 任一到期赛季结算失败都会增加 failed，可由告警持续观测重试情况。
	RankSettlementTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "rank_settlement_total",
		Help: "Total rank season settlement runs by result (ok|failed).",
	}, []string{"result"})
)
