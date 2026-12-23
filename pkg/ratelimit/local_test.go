package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestLocalLimiterConcurrentAllow 验证分片限流器在并发下仍按 key 精确计数，
// 并覆盖分片后的桶查找/创建路径。
func TestLocalLimiterConcurrentAllow(t *testing.T) {
	l := NewLocalLimiter(0)
	const limit = 100
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Allow("player:42", limit, time.Minute) {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != limit {
		t.Fatalf("expected %d allowed in burst, got %d", limit, got)
	}
	// 不同 key 独立计数，不能受已耗尽 key 影响
	if !l.Allow("player:43", limit, time.Minute) {
		t.Fatal("independent key should not be limited")
	}
}

// TestLocalLimiterNilSafe 验证 nil 限流器直接放行，兼容未启用限流场景。
func TestLocalLimiterNilSafe(t *testing.T) {
	var l *LocalLimiter
	if !l.Allow("k", 1, time.Second) {
		t.Fatal("nil limiter should allow")
	}
}
