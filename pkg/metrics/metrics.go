// Package metrics 统一定义并暴露 Prometheus 指标。
//
// 所有服务共用同一组指标定义，通过标签区分服务/接口/结果。
// 指标在包初始化时注册到默认 Registry，服务只需启动 metrics HTTP 端点。
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

var (
	// HTTPRequestsTotal 统计网关 HTTP 请求数。
	HTTPRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total number of HTTP requests.",
	}, []string{"service", "method", "path", "code"})

	// HTTPDuration 统计网关 HTTP 请求耗时。
	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"service", "method", "path"})

	// GRPCRequestsTotal 统计内部 gRPC 调用数。
	GRPCRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "grpc_requests_total",
		Help: "Total number of gRPC requests.",
	}, []string{"method", "code"})

	// GRPCDuration 统计内部 gRPC 调用耗时。
	GRPCDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "grpc_request_duration_seconds",
		Help:    "gRPC request latency in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method"})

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

	// NATSConsumedTotal 统计 NATS 消息消费结果。
	NATSConsumedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "nats_consumed_total",
		Help: "Total NATS messages consumed by subject and result.",
	}, []string{"subject", "result"})

	// MQConsumedTotal 统计消息消费结果，兼容 NATS 与 Kafka 两种驱动。
	MQConsumedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mq_consumed_total",
		Help: "Total messages consumed by driver, subject and result.",
	}, []string{"driver", "subject", "result"})

	// MQConsumeDuration 统计单条消息业务处理耗时，便于发现慢消费与分区阻塞。
	MQConsumeDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mq_consume_duration_seconds",
		Help:    "Message handler duration in seconds by driver, subject and result.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5},
	}, []string{"driver", "subject", "result"})

	// MQPublishedTotal 统计消息发布结果，用于发现 Broker 抖动。
	MQPublishedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mq_published_total",
		Help: "Total messages published by driver, subject and result.",
	}, []string{"driver", "subject", "result"})

	// MQConsumeDuration 与 MQPublishDuration 分开，避免发布同步等待与消费处理混淆。
	MQPublishDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mq_publish_duration_seconds",
		Help:    "Message publish duration in seconds by driver and subject.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5},
	}, []string{"driver", "subject"})

	// OutboxRelayFailedTotal 统计 outbox 单条事件发布失败次数。
	OutboxRelayFailedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_relay_failed_total",
		Help: "Total outbox events that failed to publish.",
	}, []string{"subject"})

	// OutboxRelayLag 统计事件从写入 outbox 到成功发布的延迟。
	// 该延迟包含消费积压等待时间，比单次发布耗时更适合做积压告警。
	OutboxRelayLag = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "outbox_relay_lag_seconds",
		Help:    "Latency from outbox event creation to successful publish in seconds.",
		Buckets: []float64{0.05, 0.1, 0.5, 1, 5, 15, 60, 300},
	}, []string{"subject"})

	// OutboxBatchDuration 统计单批 outbox relay 用时（含事务与发布）。
	OutboxBatchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "outbox_relay_batch_duration_seconds",
		Help:    "Duration of one outbox relay batch in seconds.",
		Buckets: []float64{0.002, 0.01, 0.05, 0.1, 0.5, 1, 5},
	})

	// ClickHouseRowsTotal 统计分析数据写入/丢弃行数，按表与结果区分。
	ClickHouseRowsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "clickhouse_rows_total",
		Help: "ClickHouse analytics rows by table and result (written|dropped|failed).",
	}, []string{"table", "result"})

	// ReconcileMismatches 是最近一次对账发现的不一致数量，按检查项区分。
	ReconcileMismatches = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "reconcile_mismatches",
		Help: "Number of data consistency mismatches found by the latest reconcile run.",
	}, []string{"check"})

	// ReconcileDuration 统计一次完整对账耗时。
	ReconcileDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "reconcile_duration_seconds",
		Help:    "Duration of one reconcile run in seconds.",
		Buckets: []float64{0.1, 0.5, 1, 5, 30, 120, 600},
	})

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

	// RateLimitRejectedTotal 统计限流拒绝数。
	RateLimitRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "ratelimit_rejected_total",
		Help: "Total requests rejected by rate limiter.",
	}, []string{"dimension"})

	// CircuitBreakerState 暴露熔断器状态：0=closed 1=half-open 2=open。
	CircuitBreakerState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "circuitbreaker_state",
		Help: "Circuit breaker state (0=closed, 1=half-open, 2=open).",
	}, []string{"target"})

	// RiskEventsTotal 统计风控事件。
	RiskEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "risk_events_total",
		Help: "Total risk events by type.",
	}, []string{"type"})
)

// Handler 返回 Prometheus 抓取处理器。
func Handler() http.Handler {
	return promhttp.Handler()
}

// Serve 在 addr 上启动 metrics HTTP 服务，并在 ctx 结束时优雅关闭。
// addr 为空时不做任何事。
func Serve(ctx context.Context, addr string, logger *zap.Logger) {
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", Handler())
	// metrics 端点也给短超时，避免异常连接长期占用抓取端口。
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() {
		logger.Info("metrics server started", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server", zap.Error(err))
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
}
