package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

const (
	// defaultLoginMaxFailures 是未配置时窗口内允许的密码失败次数。
	defaultLoginMaxFailures = 5
	// defaultLoginFailWindow 是未配置时的失败计数窗口。
	defaultLoginFailWindow = 10 * time.Minute
	// defaultLoginLockDuration 是未配置时的账号临时锁定时长。
	defaultLoginLockDuration = 15 * time.Minute
	// loginFailKeyPrefix/loginLockKeyPrefix 是登录失败计数与锁定标记的 Redis key 前缀。
	// key 使用用户名 SHA-256 哈希而非明文，避免 Redis 数据泄露用户名或特殊字符注入 key。
	loginFailKeyPrefix = "account:login_fail:{"
	loginLockKeyPrefix = "account:login_lock:{"
)

// accountSecurity 是归一化后的登录安全策略。
type accountSecurity struct {
	maxFailures int
	failWindow  time.Duration
	lockTTL     time.Duration
	failClosed  bool
}

// Options 是 account 服务的可选配置集合。
//
// 使用可选函数而不是扩展 New 的固定参数，保持既有调用方与测试构造方式兼容。
type Options struct {
	Security config.AccountSecurityConfig
}

// Option 修改 account 服务可选配置。
type Option func(*Options)

// WithSecurityConfig 注入登录失败锁定配置；未配置字段回退安全默认值。
func WithSecurityConfig(cfg config.AccountSecurityConfig) Option {
	return func(o *Options) { o.Security = cfg }
}

// normalizeAccountSecurity 将 YAML 配置归一化为运行时策略，<=0 的阈值回退默认值。
func normalizeAccountSecurity(cfg config.AccountSecurityConfig) accountSecurity {
	p := accountSecurity{
		maxFailures: defaultLoginMaxFailures,
		failWindow:  defaultLoginFailWindow,
		lockTTL:     defaultLoginLockDuration,
		failClosed:  cfg.RedisFailClosed,
	}
	if cfg.MaxFailures > 0 {
		p.maxFailures = cfg.MaxFailures
	}
	if cfg.FailWindowSeconds > 0 {
		p.failWindow = time.Duration(cfg.FailWindowSeconds) * time.Second
	}
	if cfg.LockSeconds > 0 {
		p.lockTTL = time.Duration(cfg.LockSeconds) * time.Second
	}
	return p
}

// loginGuard 抽象登录失败计数与锁定存储，便于单测注入故障与内存实现。
//
// 真实实现使用 Redis，保证多副本共享同一账号的失败计数与锁定状态。
type loginGuard interface {
	// Locked 返回账号当前是否处于登录锁定状态。
	Locked(ctx context.Context, username string) (bool, error)
	// RecordFailure 记录一次失败；返回本次失败是否触发锁定。
	RecordFailure(ctx context.Context, username string) (bool, error)
	// Clear 清除失败计数（登录成功或解锁时调用）。
	Clear(ctx context.Context, username string) error
	// Unlock 清除失败计数与锁定标记，返回解锁前是否处于锁定状态。
	Unlock(ctx context.Context, username string) (bool, error)
}

// redisLoginGuard 基于 Redis 的登录失败计数与锁定实现。
type redisLoginGuard struct {
	rdb         redis.UniversalClient
	maxFailures int
	failWindow  time.Duration
	lockTTL     time.Duration
}

// recordFailureScript 原子完成 INCR + 首次设置窗口过期 + 达到阈值写锁定 key 并清计数。
//
// 使用 Lua 避免 INCR 与 EXPIRE/SET 之间的并发丢过期时间，防止失败计数永久驻留。
var recordFailureScript = redis.NewScript(`
local failKey = KEYS[1]
local lockKey = KEYS[2]
local maxFailures = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local lockSeconds = tonumber(ARGV[3])
local n = redis.call('INCR', failKey)
if n == 1 then
  redis.call('EXPIRE', failKey, window)
end
if n >= maxFailures then
  redis.call('SET', lockKey, '1', 'EX', lockSeconds)
  redis.call('DEL', failKey)
  return 1
end
return 0
`)

// newRedisLoginGuard 构造 Redis 登录守卫。
func newRedisLoginGuard(rdb redis.UniversalClient, sec accountSecurity) *redisLoginGuard {
	return &redisLoginGuard{
		rdb:         rdb,
		maxFailures: sec.maxFailures,
		failWindow:  sec.failWindow,
		lockTTL:     sec.lockTTL,
	}
}

// Locked 检查锁定 key 是否存在。
func (g *redisLoginGuard) Locked(ctx context.Context, username string) (bool, error) {
	n, err := g.rdb.Exists(ctx, loginLockKey(username)).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RecordFailure 通过 Lua 脚本原子累加失败次数并在达到阈值时写锁定标记。
func (g *redisLoginGuard) RecordFailure(ctx context.Context, username string) (bool, error) {
	windowSec := int64(g.failWindow / time.Second)
	if windowSec <= 0 {
		windowSec = 1
	}
	lockSec := int64(g.lockTTL / time.Second)
	if lockSec <= 0 {
		lockSec = 1
	}
	res, err := recordFailureScript.Run(ctx, g.rdb,
		[]string{loginFailKey(username), loginLockKey(username)},
		g.maxFailures, windowSec, lockSec).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

// Clear 删除失败计数 key，保留锁定标记（正常登录路径不会在锁定期间到达）。
func (g *redisLoginGuard) Clear(ctx context.Context, username string) error {
	return g.rdb.Del(ctx, loginFailKey(username)).Err()
}

// Unlock 清理失败计数与锁定标记，并在事务管道内读取解锁前是否已被锁定。
func (g *redisLoginGuard) Unlock(ctx context.Context, username string) (bool, error) {
	lockKey := loginLockKey(username)
	pipe := g.rdb.TxPipeline()
	exists := pipe.Exists(ctx, lockKey)
	pipe.Del(ctx, loginFailKey(username), lockKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return false, err
	}
	return exists.Val() > 0, nil
}

// loginFailKey 构造失败计数 key，用户名经 SHA-256 哈希避免明文与 key 注入。
func loginFailKey(username string) string {
	return loginFailKeyPrefix + hashUsername(username) + "}"
}

// loginLockKey 构造锁定标记 key，与失败计数使用同一哈希保证对应关系。
func loginLockKey(username string) string {
	return loginLockKeyPrefix + hashUsername(username) + "}"
}

// hashUsername 返回用户名 SHA-256 十六进制摘要。
func hashUsername(username string) string {
	sum := sha256.Sum256([]byte(username))
	return hex.EncodeToString(sum[:])
}

// checkLoginLocked 在密码校验前检查账号是否被锁定；Redis 故障按策略 fail-open 或 fail-close。
func (s *Service) checkLoginLocked(ctx context.Context, username string) error {
	if s.guard == nil {
		return nil
	}
	locked, err := s.guard.Locked(ctx, username)
	if err != nil {
		return s.loginDependencyError("check login lock", err)
	}
	if locked {
		return status.Error(codes.ResourceExhausted, "too many failed login attempts, try again later")
	}
	return nil
}

// recordLoginFailure 记录密码失败并打点；达到阈值触发锁定时增加锁定指标。
//
// 无论用户名是否存在都走同一路径，保持未注册与已注册账号的响应和锁定行为一致，避免枚举。
func (s *Service) recordLoginFailure(ctx context.Context, username string) {
	metrics.AccountLoginFailuresTotal.Inc()
	if s.guard == nil {
		return
	}
	locked, err := s.guard.RecordFailure(ctx, username)
	if err != nil {
		_ = s.loginDependencyError("record login failure", err)
		return
	}
	if locked {
		metrics.AccountLoginLockedTotal.Inc()
		s.logger.Info("account login temporarily locked", zap.String("username_hash", hashUsername(username)))
	}
}

// clearLoginFailures 在密码校验成功后清除失败计数；清理失败仅记录日志与指标，不回滚登录结果。
func (s *Service) clearLoginFailures(ctx context.Context, username string) {
	if s.guard == nil {
		return
	}
	if err := s.guard.Clear(ctx, username); err != nil {
		if s.security.failClosed {
			s.logger.Warn("clear login failures failed", zap.Error(err))
			return
		}
		metrics.AccountLoginLockDependencyFailOpenTotal.Inc()
		s.logger.Warn("clear login failures failed, continue login", zap.Error(err))
	}
}

// loginDependencyError 统一处理登录锁定依赖故障：fail-close 返回 Unavailable，默认 fail-open 打点放行。
func (s *Service) loginDependencyError(op string, err error) error {
	if s.security.failClosed {
		s.logger.Error("login lock dependency failed, fail-closed", zap.String("op", op), zap.Error(err))
		return status.Error(codes.Unavailable, "login temporarily unavailable")
	}
	metrics.AccountLoginLockDependencyFailOpenTotal.Inc()
	s.logger.Warn("login lock dependency failed, fail-open", zap.String("op", op), zap.Error(err))
	return nil
}
