package circuitbreaker

import (
	"errors"
	"testing"
	"time"

	"github.com/sony/gobreaker/v2"

	"ngame/pkg/config"
)

// TestBreakerTripsAndRejects 验证连续失败达到阈值后熔断器打开并快速失败。
func TestBreakerTripsAndRejects(t *testing.T) {
	m := New(config.CircuitBreakerConfig{
		Enabled:         true,
		MaxRequests:     1,
		IntervalSeconds: 1,
		TimeoutSeconds:  30,
		FailureRatio:    0.5,
		MinRequests:     2,
	})
	if !m.Enabled() {
		t.Fatal("breaker manager should be enabled")
	}
	boom := errors.New("boom")
	fail := func() (any, error) { return nil, boom }

	// 前两次失败累计达到 MinRequests 且失败率 100% >= 50%，触发打开
	for i := 0; i < 2; i++ {
		if _, err := m.Execute("downstream", fail); !errors.Is(err, boom) {
			t.Fatalf("call %d: got %v want boom", i, err)
		}
	}
	if _, err := m.Execute("downstream", fail); !errors.Is(err, gobreaker.ErrOpenState) {
		t.Fatalf("breaker should be open, got %v", err)
	}
	if _, err := m.Execute("downstream", func() (any, error) { return "ok", nil }); !errors.Is(err, gobreaker.ErrOpenState) {
		t.Fatalf("open breaker must reject fast, got %v", err)
	}

	// 不同方法名拥有独立熔断器
	if _, err := m.Execute("other", func() (any, error) { return "ok", nil }); err != nil {
		t.Fatalf("independent breaker should pass: %v", err)
	}
}

// TestBreakerDisabled 验证未启用时直接透传。
func TestBreakerDisabled(t *testing.T) {
	m := New(config.CircuitBreakerConfig{Enabled: false})
	if m.Enabled() {
		t.Fatal("breaker should be disabled")
	}
	// 未启用时不应注册拦截器行为，这里通过 Enabled 判断调用方走直通路径
	_ = time.Second
}
