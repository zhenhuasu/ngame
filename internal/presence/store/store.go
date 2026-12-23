package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"ngame/pkg/lock"
)

// heartbeatScript 在 Redis 服务端计算过期时间，避免多实例时钟漂移导致在线判定不一致。
//
// KEYS[1] 为某个 Region/分片对应的 ZSET；
// ARGV[1] 为 player_id，ARGV[2] 为心跳 TTL 毫秒数，ARGV[3] 为 key 兜底空闲 TTL 毫秒数。
// 单 key 操作，兼容 Redis Cluster，无需 hash tag 固定到同一 slot。
var heartbeatScript = redis.NewScript(`
local t = redis.call('TIME')
local now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local expire_at = now_ms + tonumber(ARGV[2])
redis.call('ZADD', KEYS[1], expire_at, ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return expire_at
`)

// Store 封装在线心跳写入、分片聚合与快照读写。
type Store struct {
	rdb         redis.UniversalClient
	shards      int
	ttl         time.Duration
	snapshotTTL time.Duration
}

// New 创建 Store；非法配置回退到默认值（64 分片、90s TTL、1h 快照 TTL）。
func New(rdb redis.UniversalClient, shards int, ttl, snapshotTTL time.Duration) *Store {
	if shards <= 0 {
		shards = 64
	}
	if ttl <= 0 {
		ttl = 90 * time.Second
	}
	if snapshotTTL <= 0 {
		snapshotTTL = time.Hour
	}
	return &Store{rdb: rdb, shards: shards, ttl: ttl, snapshotTTL: snapshotTTL}
}

// Heartbeat 刷新玩家在线状态。
//
// 通过 FNV-1a 把 player_id 稳定映射到分片，使 50 万在线玩家的写入分散到不同 slot，
// 同时同一玩家始终落入同一分片，ZSET member 天然去重。
func (s *Store) Heartbeat(ctx context.Context, region string, playerID int64) error {
	shard := shardIndex(playerID, s.shards)
	key := onlineKey(region, shard)
	ttlMs := s.ttl.Milliseconds()
	// key 兜底 TTL 取心跳 TTL 的 4 倍，保证活跃分片 key 不会在成员仍有效时丢失，
	// 同时避免某个 Region 下线后 key 永久残留。
	idleMs := ttlMs * 4
	if idleMs < int64(5*time.Minute/time.Millisecond) {
		idleMs = int64(5 * time.Minute / time.Millisecond)
	}
	return heartbeatScript.Run(
		ctx,
		s.rdb,
		[]string{key},
		strconv.FormatInt(playerID, 10),
		ttlMs,
		idleMs,
	).Err()
}

// Aggregate 清理各分片过期成员并统计当前在线人数，同时更新各 Region 历史峰值。
//
// 单个分片使用 pipeline 批量执行 ZREMRANGEBYSCORE + ZCARD，go-redis ClusterClient
// 会按 slot 把命令分发到对应节点；任一命令失败即返回错误，避免写入不完整快照。
func (s *Store) Aggregate(ctx context.Context, regions []string) (*Snapshot, error) {
	now, err := s.rdb.Time(ctx).Result()
	if err != nil {
		return nil, err
	}
	nowMs := now.UnixMilli()

	snap := &Snapshot{
		Regions:     make(map[string]RegionStats, len(regions)),
		UpdatedAtMs: nowMs,
	}
	for _, region := range regions {
		online, err := s.countOnline(ctx, region, nowMs)
		if err != nil {
			return nil, err
		}
		peak, err := s.bumpPeak(ctx, region, online)
		if err != nil {
			return nil, err
		}
		snap.Regions[region] = RegionStats{Online: online, Peak: peak}
		snap.Total += online
	}
	return snap, nil
}

// countOnline 清理分片过期成员后求和得到精确在线人数。
//
// 用 Redis TIME 得到的 nowMs 做 score 截断，与心跳脚本使用同一时间基准。
func (s *Store) countOnline(ctx context.Context, region string, nowMs int64) (int64, error) {
	nowStr := strconv.FormatInt(nowMs, 10)
	zcardCmds := make([]*redis.IntCmd, s.shards)
	_, err := s.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for shard := 0; shard < s.shards; shard++ {
			key := onlineKey(region, shard)
			pipe.ZRemRangeByScore(ctx, key, "-inf", nowStr)
			zcardCmds[shard] = pipe.ZCard(ctx, key)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	var total int64
	for _, cmd := range zcardCmds {
		total += cmd.Val()
	}
	return total, nil
}

// bumpPeak 读取并更新 Region 历史峰值。
//
// 聚合任务通过分布式锁选主，因此这里的读改写不存在多实例并发覆盖；
// 峰值 key 不设置过期时间，服务重启或快照过期后仍能保留历史最高在线。
func (s *Store) bumpPeak(ctx context.Context, region string, online int64) (int64, error) {
	key := peakKey(region)
	cur, err := s.rdb.Get(ctx, key).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return 0, err
	}
	if cur >= online {
		return cur, nil
	}
	if err := s.rdb.Set(ctx, key, online, 0).Err(); err != nil {
		return 0, err
	}
	return online, nil
}

// SaveSnapshot 写入最新在线快照，并设置兜底 TTL 防止长期无更新时残留。
func (s *Store) SaveSnapshot(ctx context.Context, snap *Snapshot) error {
	raw, err := encodeSnapshot(snap)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, snapshotKey, raw, s.snapshotTTL).Err()
}

// LoadSnapshot 读取最新在线快照；快照不存在时返回 (nil, nil)。
func (s *Store) LoadSnapshot(ctx context.Context) (*Snapshot, error) {
	raw, err := s.rdb.Get(ctx, snapshotKey).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeSnapshot(raw)
}

// AcquireAggregateLock 尝试获取聚合任务分布式锁，确保多副本只有一个实例执行聚合。
func (s *Store) AcquireAggregateLock(ctx context.Context, ttl time.Duration) (func(), bool, error) {
	return lock.Acquire(ctx, s.rdb, aggregateLock, ttl)
}

// shardIndex 使用 FNV-1a 对 player_id 做稳定哈希分片。
func shardIndex(playerID int64, shards int) int {
	if shards <= 0 {
		shards = 1
	}
	var h uint32 = 2166136261
	for _, c := range strconv.FormatInt(playerID, 10) {
		h ^= uint32(c)
		h *= 16777619
	}
	return int(h % uint32(shards))
}

// onlineKey 生成 Region/分片对应的在线 ZSET key。
// 不同分片的完整 key 哈希到不同 slot，天然分散到 Redis Cluster 各节点。
func onlineKey(region string, shard int) string {
	return fmt.Sprintf("%s%s:%d", onlineKeyPrefix, region, shard)
}

// peakKey 生成 Region 历史峰值的 Redis key。
func peakKey(region string) string {
	return peakKeyPrefix + region
}
