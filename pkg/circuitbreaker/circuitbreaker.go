// Package circuitbreaker 基于 sony/gobreaker 封装按下游维度的熔断器，
// 并提供 gRPC 客户端拦截器。
package circuitbreaker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sony/gobreaker/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

// Manager 按名称（通常是下游服务/方法）维护熔断器。
type Manager struct {
	mu       sync.RWMutex
	breakers map[string]*gobreaker.CircuitBreaker[any]
	settings gobreaker.Settings
	enabled  bool
}

// New 创建熔断管理器。
func New(cfg config.CircuitBreakerConfig) *Manager {
	interval := time.Duration(cfg.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 30 * time.Second
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ratio := cfg.FailureRatio
	if ratio <= 0 {
		ratio = 0.5
	}
	minReq := cfg.MinRequests
	if minReq == 0 {
		minReq = 10
	}
	maxReq := cfg.MaxRequests
	if maxReq == 0 {
		maxReq = 5
	}
	return &Manager{
		breakers: map[string]*gobreaker.CircuitBreaker[any]{},
		enabled:  cfg.Enabled,
		settings: gobreaker.Settings{
			MaxRequests: maxReq,
			Interval:    interval,
			Timeout:     timeout,
			ReadyToTrip: func(counts gobreaker.Counts) bool {
				if counts.Requests < minReq {
					return false
				}
				return float64(counts.TotalFailures)/float64(counts.Requests) >= ratio
			},
			OnStateChange: func(name string, _, to gobreaker.State) {
				metrics.CircuitBreakerState.WithLabelValues(name).Set(float64(to))
			},
		},
	}
}

// Enabled 返回是否启用熔断。
func (m *Manager) Enabled() bool {
	return m != nil && m.enabled
}

func (m *Manager) get(name string) *gobreaker.CircuitBreaker[any] {
	m.mu.RLock()
	b := m.breakers[name]
	m.mu.RUnlock()
	if b != nil {
		return b
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if b = m.breakers[name]; b != nil {
		return b
	}
	s := m.settings
	s.Name = name
	b = gobreaker.NewCircuitBreaker[any](s)
	m.breakers[name] = b
	metrics.CircuitBreakerState.WithLabelValues(name).Set(0)
	return b
}

// Execute 在熔断器保护下执行 fn。
func (m *Manager) Execute(name string, fn func() (any, error)) (any, error) {
	return m.get(name).Execute(fn)
}

// UnaryClientInterceptor 返回 gRPC 客户端熔断拦截器。
// 未启用熔断时直接透传。
func (m *Manager) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if !m.Enabled() {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		_, err := m.Execute(method, func() (any, error) {
			return nil, invoker(ctx, method, req, reply, cc, opts...)
		})
		// 把 gobreaker 的内部错误转换为明确的 gRPC 状态，便于上游识别
		if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
			return status.Error(codes.Unavailable, "circuit breaker open")
		}
		return err
	}
}
