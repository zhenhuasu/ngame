package store

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// incrWithTTL 是 Redis 原子递增并首次设置过期的 Lua 脚本，
// 避免 INCR 与 EXPIRE 之间进程宕机导致计数 key 永不过期。
var incrWithTTL = redis.NewScript(`
local cur = redis.call('INCR', KEYS[1])
if cur == 1 then
  redis.call('EXPIRE', KEYS[1], ARGV[1])
end
return cur
`)

// IncrQuota 原子递增计数并在首次创建时设置 TTL，返回当前计数。
func (s *Store) IncrQuota(ctx context.Context, key string, ttlSeconds int) (int64, error) {
	res, err := incrWithTTL.Run(ctx, s.rdb, []string{key}, ttlSeconds).Int64()
	if err != nil {
		return 0, err
	}
	return res, nil
}

// AllowQuota 判断本次配额请求是否在限制内。
//
// 未启用 Redis 或 limit<=0 时恒允许；Redis 异常返回 (true, err)，
// 由调用方按既有降级策略放行并记录降级指标（DB 唯一键/计数兜底）。
func (s *Store) AllowQuota(ctx context.Context, key string, limit, ttlSeconds int) (bool, error) {
	if !s.Enabled() || limit <= 0 {
		return true, nil
	}
	res, err := s.IncrQuota(ctx, key, ttlSeconds)
	if err != nil {
		return true, err
	}
	return res <= int64(limit), nil
}

// TryConsumeQuota 占用一次配额，返回是否实际持有计数以及是否允许通过。
//
// 与 AllowQuota 的区别：调用方在后续步骤失败时需要归还名额（ReleaseQuota），
// 因此这里区分“超限未占用（held=false）”与“占用成功（held=true）”。
func (s *Store) TryConsumeQuota(ctx context.Context, key string, limit, ttlSeconds int) (held, allowed bool, err error) {
	if !s.Enabled() || limit <= 0 {
		return false, true, nil
	}
	res, err := s.IncrQuota(ctx, key, ttlSeconds)
	if err != nil {
		return false, true, err
	}
	if res > int64(limit) {
		return false, false, nil
	}
	return true, true, nil
}

// ReleaseQuota 归还一次已占用的配额；未启用 Redis 时为空操作。
func (s *Store) ReleaseQuota(ctx context.Context, key string) error {
	if !s.Enabled() {
		return nil
	}
	return s.rdb.Decr(ctx, key).Err()
}
