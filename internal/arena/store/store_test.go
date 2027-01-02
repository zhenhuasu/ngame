package store

import (
	"context"
	"testing"
	"time"
)

// TestLockKeysAndDisabledFallback 验证锁 key 命名稳定，且未配置 Redis 时锁操作降级放行。
func TestLockKeysAndDisabledFallback(t *testing.T) {
	if got := DefenseLockKey(7, 1001); got != "lock:arena:defense:7:1001" {
		t.Fatalf("DefenseLockKey=%q", got)
	}
	if got := SeasonSettleLockKey(7); got != "lock:arena:season_settle:7" {
		t.Fatalf("SeasonSettleLockKey=%q", got)
	}
	s := New(nil)
	if s.Enabled() {
		t.Fatal("nil rdb should be disabled")
	}
	release, ok, err := s.AcquireDefenseLock(context.Background(), 7, 1001, time.Second)
	if err != nil || !ok || release == nil {
		t.Fatalf("disabled acquire unexpected: ok=%v err=%v", ok, err)
	}
	release()
	release, ok, err = s.AcquireSeasonSettleLock(context.Background(), 7, time.Second)
	if err != nil || !ok || release == nil {
		t.Fatalf("disabled season acquire unexpected: ok=%v err=%v", ok, err)
	}
	release()
}
