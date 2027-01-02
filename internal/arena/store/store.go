// Package store 封装 arena 服务的 Redis 锁与 key 规则。
//
// arena 的排名权威源是 MySQL，Redis 仅用于多副本场景下的互斥锁；
// 将 key 构造与锁获取集中到 store，避免 service 层散落硬编码 key 与直接操作 rdb。
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"ngame/pkg/lock"
)

// Store 封装 arena 的 Redis 操作；rdb 为 nil 时视为未启用，锁操作直接放行。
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

// DefenseLockKey 返回玩家保存防守阵容的互斥锁 key。
func DefenseLockKey(seasonID, playerID int64) string {
	return fmt.Sprintf("lock:arena:defense:%d:%d", seasonID, playerID)
}

// SeasonSettleLockKey 返回赛季结算的互斥锁 key。
func SeasonSettleLockKey(seasonID int64) string {
	return fmt.Sprintf("lock:arena:season_settle:%d", seasonID)
}

// AcquireDefenseLock 获取防守保存锁；未启用 Redis 时返回空释放函数与 ok=true。
func (s *Store) AcquireDefenseLock(ctx context.Context, seasonID, playerID int64, ttl time.Duration) (func(), bool, error) {
	return s.acquire(ctx, DefenseLockKey(seasonID, playerID), ttl)
}

// AcquireSeasonSettleLock 获取赛季结算锁；未启用 Redis 时返回空释放函数与 ok=true。
func (s *Store) AcquireSeasonSettleLock(ctx context.Context, seasonID int64, ttl time.Duration) (func(), bool, error) {
	return s.acquire(ctx, SeasonSettleLockKey(seasonID), ttl)
}

func (s *Store) acquire(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if !s.Enabled() {
		return func() {}, true, nil
	}
	return lock.Acquire(ctx, s.rdb, key, ttl)
}
