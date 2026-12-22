// Package lock 提供基于 Redis 的分布式锁。
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/redis/go-redis/v9"
)

// releaseScript 仅在锁仍由当前持有者持有时才删除，避免误删他人的锁。
var releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("del", KEYS[1])
else
    return 0
end`)

// Acquire 尝试获取锁。成功返回释放函数；失败返回 ok=false。
// rdb 使用 UniversalClient 以兼容单实例、Sentinel 与 Cluster。
func Acquire(ctx context.Context, rdb redis.UniversalClient, key string, ttl time.Duration) (release func(), ok bool, err error) {
	token := randomToken()
	ok, err = rdb.SetNX(ctx, key, token, ttl).Result()
	if err != nil || !ok {
		return nil, false, err
	}
	return func() {
		// 释放时使用独立 context，避免调用方 ctx 已取消导致锁无法释放
		_, _ = releaseScript.Run(context.Background(), rdb, []string{key}, token).Result()
	}, true, nil
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
