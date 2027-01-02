// Package store 封装 social 服务的 Redis key、Lua 脚本、配额、缓存与锁。
//
// 将 Redis 细节集中到 store 层后，service 只表达业务降级语义（失败是否阻断），
// 同时所有 key 命名与 TTL 规则集中维护，便于校验 Redis Cluster 同槽约束。
package store

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"ngame/pkg/lock"
)

// Store 封装 social 的 Redis 操作；rdb 为 nil 时视为未启用，所有方法安全降级。
type Store struct {
	rdb redis.UniversalClient
}

// New 创建 Store；rdb 允许为 nil（单测或未配置 Redis 的部署）。
func New(rdb redis.UniversalClient) *Store {
	return &Store{rdb: rdb}
}

// Enabled 返回是否配置了 Redis 客户端。
func (s *Store) Enabled() bool {
	return s != nil && s.rdb != nil
}

// itoa 将 int64 转为十进制字符串，供 key 构造复用。
func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

// AcquireLock 获取分布式锁；未启用 Redis 时返回空释放函数与 ok=true。
func (s *Store) AcquireLock(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if !s.Enabled() {
		return func() {}, true, nil
	}
	return lock.Acquire(ctx, s.rdb, key, ttl)
}
