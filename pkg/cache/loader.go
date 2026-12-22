package cache

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

// Loader 组合本地缓存、Redis 与 singleflight，提供 JSON 对象的读穿透能力。
//
// 读取顺序：本地缓存 → Redis → loader 回源。
// 回源成功后同时回填 Redis 与本地缓存；Redis 故障时自动降级为本地缓存 + 回源，
// 不因为缓存层异常阻断核心业务。
type Loader struct {
	local  *Local
	rdb    redis.UniversalClient
	prefix string
	ttl    time.Duration
	group  singleflight.Group
}

// NewLoader 创建两级缓存加载器。
// rdb 允许为 nil（仅本地缓存）；ttl<=0 时默认 60 秒。
func NewLoader(local *Local, rdb redis.UniversalClient, prefix string, ttl time.Duration) *Loader {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &Loader{
		local:  local,
		rdb:    rdb,
		prefix: prefix,
		ttl:    ttl,
		group:  singleflight.Group{},
	}
}

// GetOrLoadJSON 读取 key 对应的 JSON 到 dest。
//
// load 返回 (value, found, err)：
//   - found=false 表示数据不存在，不会写入缓存；
//   - err!=nil 表示回源失败，直接返回错误。
//
// 返回值 found 表示最终是否命中/加载到数据。
func (l *Loader) GetOrLoadJSON(
	ctx context.Context,
	key string,
	dest any,
	load func(context.Context) (any, bool, error),
) (bool, error) {
	fullKey := l.prefix + key

	// 1. 本地缓存：最快路径，不产生网络开销
	if raw, ok := l.local.Get(fullKey); ok {
		if json.Unmarshal(raw, dest) == nil {
			return true, nil
		}
		l.local.Delete(fullKey)
	}

	// 2. Redis 共享缓存
	if raw, ok := l.getRedis(ctx, fullKey); ok {
		if json.Unmarshal(raw, dest) == nil {
			l.local.Set(fullKey, raw)
			return true, nil
		}
		// 缓存内容损坏时删除，避免持续反序列化失败
		if l.rdb != nil {
			_ = l.rdb.Del(ctx, fullKey).Err()
		}
	}

	// 3. singleflight 合并同一 key 的并发回源。
	// 返回值为序列化后的 JSON 字节；nil 表示数据不存在。
	v, err, _ := l.group.Do(fullKey, func() (any, error) {
		// double-check：可能在等待期间已有其他请求回填了 Redis
		if raw, ok := l.getRedis(context.WithoutCancel(ctx), fullKey); ok {
			l.local.Set(fullKey, raw)
			return raw, nil
		}
		val, found, err := load(context.WithoutCancel(ctx))
		if err != nil {
			return nil, err
		}
		if !found {
			return []byte(nil), nil
		}
		raw, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		if l.rdb != nil {
			_ = l.rdb.Set(context.WithoutCancel(ctx), fullKey, raw, l.ttl).Err()
		}
		l.local.Set(fullKey, raw)
		return raw, nil
	})
	if err != nil {
		return false, err
	}
	raw, _ := v.([]byte)
	if len(raw) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return false, err
	}
	return true, nil
}

// getRedis 读取 Redis 原始字节；未命中或 Redis 故障都返回 false，
// 由调用方继续走回源路径，避免缓存层异常放大为业务故障。
func (l *Loader) getRedis(ctx context.Context, fullKey string) ([]byte, bool) {
	if l.rdb == nil {
		return nil, false
	}
	raw, err := l.rdb.Get(ctx, fullKey).Bytes()
	if err == nil {
		return raw, true
	}
	if !errors.Is(err, redis.Nil) {
		return nil, false
	}
	return nil, false
}

// Invalidate 删除本地与 Redis 中的缓存，用于写操作后的缓存失效。
func (l *Loader) Invalidate(ctx context.Context, key string) error {
	fullKey := l.prefix + key
	l.local.Delete(fullKey)
	if l.rdb == nil {
		return nil
	}
	return l.rdb.Del(ctx, fullKey).Err()
}
