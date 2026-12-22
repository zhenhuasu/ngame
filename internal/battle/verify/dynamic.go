package verify

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// DynamicSettings 是可热更新的校验策略，写入 Redis key（默认 cfg:battle:verify）。
type DynamicSettings struct {
	Mode       string   `json:"mode"`
	SampleRate *float64 `json:"sample_rate,omitempty"`
}

// Dynamic 读取并缓存 Redis 中的动态校验策略。
//
// 缓存 5 秒：既能让线上热切换在秒级生效，又避免每次结算都访问 Redis。
// Redis 不可用时回退到静态配置（返回 false），不阻断结算主流程。
type Dynamic struct {
	rdb    redis.UniversalClient
	key    string
	ttl    time.Duration
	mu     sync.Mutex
	cached DynamicSettings
	found  bool
	at     time.Time
}

// NewDynamic 创建动态策略读取器。key 为空时使用默认键 cfg:battle:verify。
func NewDynamic(rdb redis.UniversalClient, key string) *Dynamic {
	if key == "" {
		key = "cfg:battle:verify"
	}
	return &Dynamic{rdb: rdb, key: key, ttl: 5 * time.Second}
}

// Get 返回当前动态覆盖配置；第二个返回值表示是否存在有效覆盖。
func (d *Dynamic) Get(ctx context.Context) (DynamicSettings, bool) {
	if d == nil || d.rdb == nil {
		return DynamicSettings{}, false
	}
	d.mu.Lock()
	if !d.at.IsZero() && time.Since(d.at) < d.ttl {
		v, ok := d.cached, d.found
		d.mu.Unlock()
		return v, ok
	}
	d.mu.Unlock()

	raw, err := d.rdb.Get(ctx, d.key).Bytes()
	var settings DynamicSettings
	found := false
	switch {
	case err == nil:
		if json.Unmarshal(raw, &settings) == nil {
			found = true
		}
	case errors.Is(err, redis.Nil):
		// 没有覆盖配置属于正常情况
	default:
		// Redis 故障时不长期缓存失败结果，下次请求再试
		return DynamicSettings{}, false
	}

	d.mu.Lock()
	d.cached, d.found, d.at = settings, found, time.Now()
	d.mu.Unlock()
	return settings, found
}
