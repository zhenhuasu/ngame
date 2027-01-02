package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// PresenceHeartbeatsTotal 统计在线心跳结果：ok / degraded（Redis 故障降级放行）。
	PresenceHeartbeatsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "presence_heartbeats_total",
		Help: "Total presence heartbeats by result (ok|degraded).",
	}, []string{"result"})

	// PresenceHeartbeatDuration 统计单次心跳写入耗时。
	PresenceHeartbeatDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "presence_heartbeat_duration_seconds",
		Help:    "Presence heartbeat latency in seconds.",
		Buckets: []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.05, 0.1, 0.5},
	})

	// PresenceOnlineCurrent 是快照中的当前在线人数，按 Region 区分。
	PresenceOnlineCurrent = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_online_current",
		Help: "Current online players from the latest presence snapshot.",
	}, []string{"region"})

	// PresenceOnlinePeak 是快照中的历史峰值在线人数，按 Region 区分。
	PresenceOnlinePeak = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_online_peak",
		Help: "Peak online players from the latest presence snapshot.",
	}, []string{"region"})

	// PresenceSnapshotStale 标记快照是否过期：1 表示过期或缺失，用于告警。
	PresenceSnapshotStale = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_snapshot_stale",
		Help: "Whether the presence snapshot is stale or missing (1=stale, 0=fresh).",
	}, []string{"region"})

	// PresenceAggregateDuration 统计一次在线聚合耗时。
	PresenceAggregateDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "presence_aggregate_duration_seconds",
		Help:    "Duration of one presence aggregation run in seconds.",
		Buckets: []float64{0.005, 0.02, 0.05, 0.1, 0.5, 1, 5},
	})

	// PresenceAggregateFailures 统计聚合或快照读写失败次数。
	PresenceAggregateFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "presence_aggregate_failures_total",
		Help: "Total presence aggregate or snapshot read/write failures.",
	})
)
