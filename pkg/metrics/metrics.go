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
	srv := &http.Server{Addr: addr, Handler: mux}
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
