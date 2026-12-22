// Package ratelimit 提供基于 Redis 的分布式滑动窗口限流与进程内按 key 令牌桶。
//
// 高并发场景下不应让每个请求都执行 Redis Lua：默认推荐普通接口使用本地令牌桶，
// 仅登录/支付等敏感接口使用 Redis 滑动窗口做全集群配额。
// 时间统一取 Redis 服务端 TIME，避免多实例时钟偏差导致窗口错乱。
package ratelimit

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"github.com/redis/go-redis/v9"
)

// slidingWindowScript 返回 1 表示放行，0 表示超限。
// ARGV[1]=limit ARGV[2]=window(微秒) ARGV[3]=member
var slidingWindowScript = redis.NewScript(`
local key = KEYS[1]
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local member = ARGV[3]
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
local count = redis.call('ZCARD', key)
if count < limit then
  redis.call('ZADD', key, now, member)
  redis.call('PEXPIRE', key, math.ceil(window / 1000) + 1000)
  return 1
end
return 0
`)

// Limiter 是 Redis 滑动窗口限流器。
type Limiter struct {
	rdb      redis.UniversalClient
	prefix   string
	failOpen bool
}

// New 创建限流器。failOpen 表示 Redis 故障时是否放行。
func New(rdb redis.UniversalClient, prefix string, failOpen bool) *Limiter {
	return &Limiter{rdb: rdb, prefix: prefix, failOpen: failOpen}
}

// Allow 判断 key 在 window 内是否还有配额。
// 返回值 error 非空表示限流器本身故障，调用方可据此决定降级策略。
func (l *Limiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	if l == nil || l.rdb == nil || limit <= 0 || window <= 0 {
		return true, nil
	}
	member := fmt.Sprintf("%d-%d", time.Now().UnixNano(), rand.Int63())
	res, err := slidingWindowScript.Run(ctx, l.rdb, []string{l.prefix + key},
		limit, window.Microseconds(), member).Int()
	if err != nil {
		return l.failOpen, err
	}
	return res == 1, nil
}
