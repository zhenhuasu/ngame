// Package service 实现在线心跳与在线人数统计的业务逻辑。
//
// 心跳只写 Redis 分片 ZSET；统计查询读取后台聚合生成的本地快照，
// Redis 故障时非核心链路降级放行并返回旧快照，避免影响登录/战斗等主流程。
package service

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	presencev1 "ngame/api/gen/go/presence/v1"
	"ngame/internal/presence/store"
	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

// Backend 抽象在线状态存储，便于单元测试注入假实现。
type Backend interface {
	Heartbeat(ctx context.Context, region string, playerID int64) error
	Aggregate(ctx context.Context, regions []string) (*store.Snapshot, error)
	LoadSnapshot(ctx context.Context) (*store.Snapshot, error)
	SaveSnapshot(ctx context.Context, snap *store.Snapshot) error
	AcquireAggregateLock(ctx context.Context, ttl time.Duration) (func(), bool, error)
}

// Service 实现 presence.v1.Presence 服务。
type Service struct {
	presencev1.UnimplementedPresenceServer

	backend Backend
	logger  *zap.Logger

	regions       []string
	regionSet     map[string]struct{}
	defaultRegion string

	aggregateInterval time.Duration
	snapshotRefresh   time.Duration
	snapshotTTL       time.Duration
	lockTTL           time.Duration
	staleAfter        time.Duration

	mu   sync.RWMutex
	snap *store.Snapshot
}

// New 构造 presence 服务并补齐默认配置。
func New(backend Backend, cfg config.PresenceConfig, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	aggregateInterval := time.Duration(cfg.AggregateIntervalSeconds) * time.Second
	if aggregateInterval <= 0 {
		aggregateInterval = 5 * time.Second
	}
	refresh := time.Duration(cfg.SnapshotRefreshSeconds) * time.Second
	if refresh <= 0 {
		refresh = 2 * time.Second
	}
	snapshotTTL := time.Duration(cfg.SnapshotTTLSeconds) * time.Second
	if snapshotTTL <= 0 {
		snapshotTTL = time.Hour
	}

	// Region 只允许小写字母、数字、下划线和短横线，避免 JWT 中的异常值污染 Redis key。
	regions := make([]string, 0, len(cfg.Regions)+1)
	regionSet := make(map[string]struct{}, len(cfg.Regions)+1)
	for _, raw := range cfg.Regions {
		r := sanitizeRegion(raw)
		if r == "" {
			continue
		}
		if _, ok := regionSet[r]; ok {
			continue
		}
		regionSet[r] = struct{}{}
		regions = append(regions, r)
	}
	defaultRegion := sanitizeRegion(cfg.DefaultRegion)
	if defaultRegion == "" {
		if len(regions) > 0 {
			defaultRegion = regions[0]
		} else {
			defaultRegion = "local"
		}
	}
	// 默认 Region 必须在聚合列表中，保证无 Region 的 JWT 也能统计到对应数据。
	if _, ok := regionSet[defaultRegion]; !ok {
		regionSet[defaultRegion] = struct{}{}
		regions = append(regions, defaultRegion)
	}

	// 聚合间隔 3 倍仍未更新即视为陈旧，最小 15s，避免偶发一次聚合失败就误报。
	staleAfter := 3 * aggregateInterval
	if staleAfter < 15*time.Second {
		staleAfter = 15 * time.Second
	}
	// 聚合锁 TTL 覆盖一次聚合的最坏耗时，进程崩溃时最多等待 TTL 后由其他副本接管。
	lockTTL := 3 * aggregateInterval
	if lockTTL < 15*time.Second {
		lockTTL = 15 * time.Second
	}

	return &Service{
		backend:           backend,
		logger:            logger,
		regions:           regions,
		regionSet:         regionSet,
		defaultRegion:     defaultRegion,
		aggregateInterval: aggregateInterval,
		snapshotRefresh:   refresh,
		snapshotTTL:       snapshotTTL,
		lockTTL:           lockTTL,
		staleAfter:        staleAfter,
	}
}

// Heartbeat 刷新玩家在线状态。
//
// Redis 写入失败时按 fail-open 处理：返回 ok=true、recorded=false，
// 让客户端保持正常心跳节奏而不把在线状态故障扩大为游戏不可用。
func (s *Service) Heartbeat(ctx context.Context, req *presencev1.HeartbeatRequest) (*presencev1.HeartbeatReply, error) {
	start := time.Now()
	defer func() {
		metrics.PresenceHeartbeatDuration.Observe(time.Since(start).Seconds())
	}()

	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	region := s.resolveRegion(req.GetRegion())
	if err := s.backend.Heartbeat(ctx, region, playerID); err != nil {
		metrics.PresenceHeartbeatsTotal.WithLabelValues("degraded").Inc()
		s.logger.Debug("presence heartbeat degraded",
			zap.Int64("player_id", playerID),
			zap.String("region", region),
			zap.Error(err))
		return &presencev1.HeartbeatReply{Ok: true, Recorded: false}, nil
	}
	metrics.PresenceHeartbeatsTotal.WithLabelValues("ok").Inc()
	return &presencev1.HeartbeatReply{Ok: true, Recorded: true}, nil
}

// GetOnline 查询指定 Region 与全服当前在线人数。
func (s *Service) GetOnline(ctx context.Context, req *presencev1.GetOnlineRequest) (*presencev1.GetOnlineReply, error) {
	region := s.resolveRegion(req.GetRegion())
	snap := s.currentSnapshot(ctx)
	stale := s.isStale(snap, time.Now())
	stats := snap.Regions[region]
	return &presencev1.GetOnlineReply{
		Online:      stats.Online,
		TotalOnline: snap.Total,
		Region:      region,
		Peak:        stats.Peak,
		UpdatedAtMs: snap.UpdatedAtMs,
		Stale:       stale,
	}, nil
}

// GetStats 返回全服与所有已配置 Region 的在线人数及峰值。
func (s *Service) GetStats(ctx context.Context, _ *presencev1.GetStatsRequest) (*presencev1.GetStatsReply, error) {
	snap := s.currentSnapshot(ctx)
	nameSet := make(map[string]struct{}, len(s.regions)+len(snap.Regions))
	for _, r := range s.regions {
		nameSet[r] = struct{}{}
	}
	for r := range snap.Regions {
		nameSet[r] = struct{}{}
	}
	names := make([]string, 0, len(nameSet))
	for r := range nameSet {
		names = append(names, r)
	}
	sort.Strings(names)

	regions := make([]*presencev1.RegionOnlineStats, 0, len(names))
	for _, r := range names {
		st := snap.Regions[r]
		regions = append(regions, &presencev1.RegionOnlineStats{
			Region: r,
			Online: st.Online,
			Peak:   st.Peak,
		})
	}
	return &presencev1.GetStatsReply{
		TotalOnline: snap.Total,
		Regions:     regions,
		UpdatedAtMs: snap.UpdatedAtMs,
		Stale:       s.isStale(snap, time.Now()),
	}, nil
}

// resolveRegion 校验并解析 Region：非法、为空或不在配置列表时回退到默认 Region。
func (s *Service) resolveRegion(raw string) string {
	r := sanitizeRegion(raw)
	if r == "" {
		return s.defaultRegion
	}
	if _, ok := s.regionSet[r]; !ok {
		return s.defaultRegion
	}
	return r
}

// sanitizeRegion 规范化 Region 标识，仅保留小写字母、数字、下划线和短横线，最长 32 字符。
func sanitizeRegion(raw string) string {
	r := strings.ToLower(strings.TrimSpace(raw))
	if r == "" || len(r) > 32 {
		return ""
	}
	for _, c := range r {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return ""
	}
	return r
}
