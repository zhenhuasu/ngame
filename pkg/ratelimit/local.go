package ratelimit

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// LocalLimiter 是按 key 隔离的进程内令牌桶限流器。
//
// 相比每请求执行 Redis ZSET Lua，本地令牌桶零网络开销，适合玩家维度/普通接口；
// 代价是多副本各自计数，因此只用于允许近似限流的场景，敏感接口仍走 Redis。
// 通过容量上限与惰性清理防止海量 player_id/ip 导致内存无限增长。
type LocalLimiter struct {
	mu      sync.Mutex
	buckets map[string]*localBucket
	max     int
	nowFunc func() time.Time
}

type localBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewLocalLimiter 创建本地限流器。max<=0 时默认 50000 个 key。
func NewLocalLimiter(max int) *LocalLimiter {
	if max <= 0 {
		max = 50000
	}
	return &LocalLimiter{
		buckets: make(map[string]*localBucket, 1024),
		max:     max,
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

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		// 容量达到上限时清理超过两个窗口未活跃的 key；仍超限则整体重置，
		// 避免高基数 key 把内存撑爆（重置只会短暂放宽限流，不影响正确性）。
		if len(l.buckets) >= l.max {
			cutoff := now.Add(-2 * window)
			for k, v := range l.buckets {
				if v.lastSeen.Before(cutoff) {
					delete(l.buckets, k)
				}
			}
			if len(l.buckets) >= l.max {
				l.buckets = make(map[string]*localBucket, 1024)
			}
		}
		burst := limit
		if burst < 1 {
			burst = 1
		}
		b = &localBucket{limiter: rate.NewLimiter(rate.Limit(rps), burst)}
		l.buckets[key] = b
	}
	b.lastSeen = now
	return b.limiter.Allow()
}
