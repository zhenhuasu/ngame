// Package session 实现网关侧的账号会话版本校验与缓存。
//
// 每个已登录请求若都直接查询 account 服务或 Redis，在 50 万 QPS 下会形成热点；
// 因此按玩家做两级缓存：本地 5s（防热点与 Redis 压力）+ Redis 30s（跨实例共享）。
// 登出会递增账号 session_version 并删除 Redis/本地缓存，使旧 JWT 尽快失效。
// 当元数据存储不可用时采用 fail-open 并打点，避免账号/缓存故障拖垮全部业务接口。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/pkg/auth"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

const (
	// cacheKeyPrefix 与 account 服务登出时删除的 key 前缀保持一致。
	cacheKeyPrefix = "account:session:"
	// defaultLocalTTL/defaultRedisTTL 是未配置时的默认缓存时长。
	defaultLocalTTL = 5 * time.Second
	defaultRedisTTL = 30 * time.Second
	// accountTimeout 限制单次会话回源耗时，防止 account 抖动拖慢网关。
	accountTimeout = 2 * time.Second
)

var (
	// errSessionExpired 表示 token 版本落后或账号不存在。
	errSessionExpired = errors.New("session expired, please login again")
	// errAccountBanned 表示账号已封禁。
	errAccountBanned = errors.New("account banned")
)

// sessionState 是缓存中的最小会话快照。
type sessionState struct {
	Version int64 `json:"v"`
	Status  int32 `json:"s"`
}

// Validator 负责比对 JWT 中的 sv 与账号当前 session_version/封禁状态。
type Validator struct {
	account  accountv1.AccountClient
	rdb      redis.UniversalClient
	local    *cache.Local
	redisTTL time.Duration
	logger   *zap.Logger
}

// NewValidator 创建会话校验器。rdb 可为 nil（仅本地缓存 + 回源 account）。
func NewValidator(account accountv1.AccountClient, rdb redis.UniversalClient, jwtCfg config.JWTConfig, logger *zap.Logger) *Validator {
	localTTL := time.Duration(jwtCfg.SessionLocalTTLSeconds) * time.Second
	if localTTL <= 0 {
		localTTL = defaultLocalTTL
	}
	redisTTL := time.Duration(jwtCfg.SessionRedisTTLSeconds) * time.Second
	if redisTTL <= 0 {
		redisTTL = defaultRedisTTL
	}
	return &Validator{
		account:  account,
		rdb:      rdb,
		local:    cache.NewLocal(50000, localTTL),
		redisTTL: redisTTL,
		logger:   logger,
	}
}

// Validate 实现 httpx.ClaimsValidator：版本不匹配/封禁返回错误（网关映射 401），
// 元数据不可用时 fail-open 并记录 fail_open 指标。
func (v *Validator) Validate(ctx context.Context, claims *auth.Claims) error {
	if v == nil {
		return nil
	}
	if claims == nil || claims.PlayerID <= 0 {
		return errSessionExpired
	}
	if v.account == nil {
		// 未注入 account 客户端属于配置异常；保持业务可用并暴露 fail_open 告警。
		metrics.SessionCheckTotal.WithLabelValues("fail_open").Inc()
		return nil
	}
	want := claims.SessionVersion
	if want <= 0 {
		// 兼容灰度前签发的旧 token：无 sv 字段视为版本 1。
		want = 1
	}
	state, found, err := v.load(ctx, claims.PlayerID)
	if err != nil {
		metrics.SessionCheckTotal.WithLabelValues("fail_open").Inc()
		if v.logger != nil {
			v.logger.Warn("session check fail-open",
				zap.Int64("player_id", claims.PlayerID), zap.Error(err))
		}
		return nil
	}
	if !found {
		metrics.SessionCheckTotal.WithLabelValues("mismatch").Inc()
		return errSessionExpired
	}
	if state.Status != 0 {
		metrics.SessionCheckTotal.WithLabelValues("banned").Inc()
		return errAccountBanned
	}
	if state.Version != want {
		metrics.SessionCheckTotal.WithLabelValues("mismatch").Inc()
		return errSessionExpired
	}
	metrics.SessionCheckTotal.WithLabelValues("ok").Inc()
	return nil
}

// load 按本地缓存 → Redis → account.GetSession 顺序读取会话快照。
// 返回 error 表示校验所需元数据不可用（调用方 fail-open）；found=false 且 err=nil 表示账号不存在。
func (v *Validator) load(ctx context.Context, playerID int64) (sessionState, bool, error) {
	var state sessionState
	key := cacheKey(playerID)
	if raw, ok := v.local.Get(key); ok {
		if err := json.Unmarshal(raw, &state); err == nil {
			return state, true, nil
		}
		v.local.Delete(key)
	}
	if v.rdb != nil {
		raw, err := v.rdb.Get(ctx, key).Bytes()
		if err == nil {
			if uerr := json.Unmarshal(raw, &state); uerr == nil {
				v.local.Set(key, raw)
				return state, true, nil
			}
			_ = v.rdb.Del(ctx, key).Err()
		} else if !errors.Is(err, redis.Nil) {
			// Redis 故障直接 fail-open，避免回源 account 被瞬时流量打垮。
			return state, false, err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, accountTimeout)
	defer cancel()
	info, err := v.account.GetSession(callCtx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil {
		// 下游故障（含超时/熔断）视为元数据不可用，由调用方 fail-open 并打点。
		return state, false, err
	}
	if !info.GetExists() {
		return state, false, nil
	}
	state = sessionState{Version: info.GetSessionVersion(), Status: info.GetStatus()}
	if state.Version <= 0 {
		state.Version = 1
	}
	raw, merr := json.Marshal(state)
	if merr == nil {
		v.local.Set(key, raw)
		if v.rdb != nil {
			if rerr := v.rdb.Set(ctx, key, raw, v.redisTTL).Err(); rerr != nil && v.logger != nil {
				v.logger.Debug("write session cache failed",
					zap.Int64("player_id", playerID), zap.Error(rerr))
			}
		}
	}
	return state, true, nil
}

// Invalidate 删除玩家会话版本缓存（当前实例本地 + Redis），用于登出后立即失效当前 token。
func (v *Validator) Invalidate(ctx context.Context, playerID int64) {
	if v == nil || playerID <= 0 {
		return
	}
	key := cacheKey(playerID)
	v.local.Delete(key)
	if v.rdb != nil {
		if err := v.rdb.Del(ctx, key).Err(); err != nil && v.logger != nil {
			v.logger.Warn("invalidate session cache failed",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
	}
}

func cacheKey(playerID int64) string {
	return cacheKeyPrefix + strconv.FormatInt(playerID, 10)
}
