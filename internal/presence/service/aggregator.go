package service

import (
	"context"
	"time"

	"go.uber.org/zap"

	"ngame/internal/presence/store"
	"ngame/pkg/metrics"
)

// Run 启动后台聚合与快照刷新循环，直到 ctx 被取消。
//
// 多副本中只有抢到 Redis 分布式锁的实例执行聚合，其他实例只刷新快照到本地缓存，
// 这样查询请求全部命中本机内存，不会因多副本部署成倍放大 Redis 读压力。
func (s *Service) Run(ctx context.Context) {
	s.aggregateOnce(ctx)
	s.refreshOnce(ctx)

	aggTicker := time.NewTicker(s.aggregateInterval)
	defer aggTicker.Stop()
	refreshTicker := time.NewTicker(s.snapshotRefresh)
	defer refreshTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-aggTicker.C:
			s.aggregateOnce(ctx)
		case <-refreshTicker.C:
			s.refreshOnce(ctx)
		}
	}
}

// AggregateOnce 执行一轮抢主聚合，供 WorkerGroup 周期调用。
func (s *Service) AggregateOnce(ctx context.Context) error {
	return s.aggregateOnce(ctx)
}

// aggregateOnce 抢主并执行一轮聚合；未抢到锁或发生错误时保留上一份快照。
func (s *Service) aggregateOnce(ctx context.Context) error {
	start := time.Now()
	defer func() {
		metrics.PresenceAggregateDuration.Observe(time.Since(start).Seconds())
	}()

	release, ok, err := s.backend.AcquireAggregateLock(ctx, s.lockTTL)
	if err != nil {
		metrics.PresenceAggregateFailures.Inc()
		s.logger.Warn("presence aggregate lock failed", zap.Error(err))
		return err
	}
	if !ok {
		return nil
	}
	defer release()

	snap, err := s.backend.Aggregate(ctx, s.regions)
	if err != nil {
		metrics.PresenceAggregateFailures.Inc()
		s.logger.Warn("presence aggregate failed", zap.Error(err))
		return err
	}
	if err := s.backend.SaveSnapshot(ctx, snap); err != nil {
		metrics.PresenceAggregateFailures.Inc()
		s.logger.Warn("presence save snapshot failed", zap.Error(err))
		return err
	}
	s.setSnapshot(snap)
	s.updateMetrics(snap)
	return nil
}

// RefreshOnce 从 Redis 刷新快照到本地缓存，供 WorkerGroup 周期调用。
func (s *Service) RefreshOnce(ctx context.Context) error {
	return s.refreshOnce(ctx)
}

// refreshOnce 从 Redis 读取最新快照到本地缓存，供本副本的查询请求直接使用。
//
// 读取失败只记录指标并保留旧快照，过期判定会随时间自动把 stale 置为 true。
func (s *Service) refreshOnce(ctx context.Context) error {
	loadCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snap, err := s.backend.LoadSnapshot(loadCtx)
	if err != nil {
		metrics.PresenceAggregateFailures.Inc()
		s.logger.Debug("presence load snapshot failed", zap.Error(err))
		s.updateMetrics(s.cachedSnapshot())
		return err
	}
	if snap != nil {
		s.setSnapshot(snap)
	}
	s.updateMetrics(s.cachedSnapshot())
	return nil
}

// cachedSnapshot 只读取本地缓存，不触发 Redis 回源，用于刷新失败时保留旧快照指标。
func (s *Service) cachedSnapshot() *store.Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap
}

// currentSnapshot 返回本地缓存快照；缓存为空时同步回源一次 Redis，避免首个请求返回空数据。
func (s *Service) currentSnapshot(ctx context.Context) *store.Snapshot {
	s.mu.RLock()
	snap := s.snap
	s.mu.RUnlock()
	if snap != nil {
		return snap
	}

	// 双重检查 + 互斥锁，避免启动瞬间大量请求同时回源 Redis；只会在无快照时发生。
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap != nil {
		return s.snap
	}
	loadCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	loaded, err := s.backend.LoadSnapshot(loadCtx)
	if err != nil || loaded == nil {
		return &store.Snapshot{Regions: map[string]store.RegionStats{}}
	}
	s.snap = loaded
	return loaded
}

// setSnapshot 原子替换本地快照。
func (s *Service) setSnapshot(snap *store.Snapshot) {
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
}

// isStale 判断快照是否缺失或超过允许的陈旧时间。
func (s *Service) isStale(snap *store.Snapshot, now time.Time) bool {
	if snap == nil || snap.UpdatedAtMs <= 0 {
		return true
	}
	return now.UnixMilli()-snap.UpdatedAtMs > s.staleAfter.Milliseconds()
}

// updateMetrics 刷新在线人数、峰值与快照陈旧指标。缺失的 Region 计为 0。
func (s *Service) updateMetrics(snap *store.Snapshot) {
	stale := s.isStale(snap, time.Now())
	for _, region := range s.regions {
		var st store.RegionStats
		if snap != nil {
			st = snap.Regions[region]
		}
		metrics.PresenceOnlineCurrent.WithLabelValues(region).Set(float64(st.Online))
		metrics.PresenceOnlinePeak.WithLabelValues(region).Set(float64(st.Peak))
		staleVal := 0.0
		if stale {
			staleVal = 1
		}
		metrics.PresenceSnapshotStale.WithLabelValues(region).Set(staleVal)
	}
}
