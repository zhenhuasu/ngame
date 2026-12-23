package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// localShardCount 是本地限流器分片数。
// 50 万 QPS 下单把全局互斥锁会造成明显竞争，按 key 分成多个桶可把锁粒度缩小约 64 倍。
const localShardCount = 64

// LocalLimiter 是按 key 隔离的进程内令牌桶限流器。
//
// 相比每请求执行 Redis ZSET Lua，本地令牌桶零网络开销，适合玩家维度/普通接口；
// 代价是多副本各自计数，因此只用于允许近似限流的场景，敏感接口仍走 Redis。
// 通过容量上限与惰性清理防止海量 player_id/ip 导致内存无限增长。
type LocalLimiter struct {
	shards  []*limiterShard
	nowFunc func() time.Time
}

type limiterShard struct {
	mu      sync.Mutex
	buckets map[string]*localBucket
	max     int
}

type localBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewLocalLimiter 创建本地限流器。max<=0 时默认 50000 个 key。
// 容量上限按分片均摊，某个分片满时只清理该分片，避免跨分片扫描。
func NewLocalLimiter(max int) *LocalLimiter {
	if max <= 0 {
		max = 50000
	}
	shardMax := (max + localShardCount - 1) / localShardCount
	if shardMax < 1 {
		shardMax = 1
	}
	shards := make([]*limiterShard, localShardCount)
	for i := range shards {
		shards[i] = &limiterShard{
			buckets: make(map[string]*localBucket, 256),
			max:     shardMax,
		}
	}
	return &LocalLimiter{
		shards:  shards,
		nowFunc: time.Now,
	}
}

// Allow 判断 key 当前是否放行。limit 为窗口内允许次数，window 为窗口时长。
//
// 令牌桶速率 = limit / window.Seconds()，突发容量 = limit，
// 既能限制长期平均速率，也允许窗口内正常突发。
func (l *LocalLimiter) Allow(key string, limit int, window time.Duration) bool {
	if l == nil || limit <= 0 || window <= 0 {
		return true
	}
	rps := float64(limit) / window.Seconds()
	now := l.nowFunc()

	shard := l.shards[fnv1a32(key)%localShardCount]
	shard.mu.Lock()
	defer shard.mu.Unlock()

	b, ok := shard.buckets[key]
	if !ok {
		// 容量达到上限时清理超过两个窗口未活跃的 key；仍超限则整体重置，
		// 避免高基数 key 把内存撑爆（重置只会短暂放宽限流，不影响正确性）。
		if len(shard.buckets) >= shard.max {
			cutoff := now.Add(-2 * window)
			for k, v := range shard.buckets {
				if v.lastSeen.Before(cutoff) {
					delete(shard.buckets, k)
				}
			}
			if len(shard.buckets) >= shard.max {
				shard.buckets = make(map[string]*localBucket, 256)
			}
		}
		burst := limit
		if burst < 1 {
			burst = 1
		}
		b = &localBucket{limiter: rate.NewLimiter(rate.Limit(rps), burst)}
		shard.buckets[key] = b
	}
	b.lastSeen = now
	return b.limiter.Allow()
}

// fnv1a32 是轻量 FNV-1a 哈希，用于把 key 稳定映射到分片。
// 不引入额外 map 或随机化，避免在每个限流请求上产生分配。
func fnv1a32(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}
