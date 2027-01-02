package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWorkerGroupEveryCancelsAndWaits 验证周期任务在 Shutdown 时取消并能等待退出。
func TestWorkerGroupEveryCancelsAndWaits(t *testing.T) {
	g := NewWorkerGroup(context.Background(), time.Second)
	var runs atomic.Int32
	stopped := make(chan struct{})
	g.Every("tick", 5*time.Millisecond, true, func(ctx context.Context) error {
		runs.Add(1)
		<-ctx.Done()
		return ctx.Err()
	})
	g.Go("blocker", func(ctx context.Context) error {
		<-ctx.Done()
		close(stopped)
		return nil
	})
	// 等待至少一轮执行，确保 worker 已启动。
	deadline := time.Now().Add(time.Second)
	for runs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := runs.Load(); got == 0 {
		t.Fatal("worker did not run immediately")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("blocker did not observe cancellation")
	}
	snaps := g.Snapshots()
	if len(snaps) != 2 {
		t.Fatalf("want 2 snapshots, got %d", len(snaps))
	}
	for _, s := range snaps {
		if s.Running {
			t.Fatalf("worker %s still running after shutdown", s.Name)
		}
	}
}

// TestWorkerGroupShutdownTimeout 验证阻塞任务超过等待上限时返回超时错误，不无限阻塞调用方。
func TestWorkerGroupShutdownTimeout(t *testing.T) {
	g := NewWorkerGroup(context.Background(), 30*time.Millisecond)
	release := make(chan struct{})
	g.Go("stuck", func(ctx context.Context) error {
		<-release
		return nil
	})
	defer close(release)
	start := time.Now()
	err := g.Shutdown(nil)
	if !errors.Is(err, ErrWorkerShutdownTimeout) {
		t.Fatalf("want shutdown timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown blocked too long: %v", elapsed)
	}
}

// TestWorkerGroupRecoversPanic 验证单轮 panic 被捕获并计入连续失败，周期任务继续运行。
func TestWorkerGroupRecoversPanic(t *testing.T) {
	g := NewWorkerGroup(context.Background(), time.Second)
	var attempts atomic.Int32
	g.Every("panics", 5*time.Millisecond, true, func(ctx context.Context) error {
		attempts.Add(1)
		panic("boom")
	})
	deadline := time.Now().Add(time.Second)
	for attempts.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if attempts.Load() < 2 {
		t.Fatalf("periodic worker stopped after panic, attempts=%d", attempts.Load())
	}
	var snap WorkerSnapshot
	for _, s := range g.Snapshots() {
		if s.Name == "panics" {
			snap = s
		}
	}
	if snap.ConsecutiveErrors == 0 || snap.LastError == nil {
		t.Fatalf("panic not recorded: %+v", snap)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// TestWorkerGroupSuccessResetsFailures 验证成功一轮后连续失败计数归零且记录成功时间。
func TestWorkerGroupSuccessResetsFailures(t *testing.T) {
	g := NewWorkerGroup(context.Background(), time.Second)
	var n atomic.Int32
	g.Every("flaky", 5*time.Millisecond, true, func(ctx context.Context) error {
		if n.Add(1) == 1 {
			return errors.New("first failed")
		}
		return nil
	})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		snaps := g.Snapshots()
		if len(snaps) == 1 && !snaps[0].LastSuccess.IsZero() && snaps[0].ConsecutiveErrors == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	snaps := g.Snapshots()
	if len(snaps) != 1 || snaps[0].LastSuccess.IsZero() || snaps[0].ConsecutiveErrors != 0 {
		t.Fatalf("failure not reset after success: %+v", snaps)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// TestWorkerGroupReadiness 验证运行中的任务视为就绪，任务退出后 readiness 失败。
func TestWorkerGroupReadiness(t *testing.T) {
	g := NewWorkerGroup(context.Background(), time.Second)
	// 尚未注册任务时没有失效 worker，视为就绪。
	if err := g.Readiness(); err != nil {
		t.Fatalf("empty group should be ready: %v", err)
	}
	g.Go("resident", func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	})
	if err := g.Readiness(); err != nil {
		t.Fatalf("running worker should be ready: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := g.Readiness(); err == nil {
		t.Fatal("stopped worker should make readiness fail")
	}
}

// TestWorkerGroupConcurrentAccess 配合 -race 验证指标/快照并发读写安全。
func TestWorkerGroupConcurrentAccess(t *testing.T) {
	g := NewWorkerGroup(context.Background(), time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.Every("race", time.Millisecond, false, func(ctx context.Context) error { return nil })
			_ = g.Snapshots()
		}()
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
