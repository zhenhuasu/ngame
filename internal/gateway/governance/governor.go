// Package governance 实现网关侧客户端版本强更校验与功能开关灰度判定。
//
// 配置来自 config 服务，使用短 TTL 本地缓存降低每请求 RPC 压力；
// 依赖异常时版本校验 fail-open 放行（或使用旧缓存）、功能开关默认关闭并打点，
// 保证配置/缓存故障不影响登录、战斗、支付等核心主链路。
package governance

import (
	"context"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/config"
)

const (
	// defaultCacheTTL 是未配置缓存秒数时的默认缓存周期。
	defaultCacheTTL = 5 * time.Second
	// configRPCTimeout 限制单次回源 config 的耗时，避免下游抖动拖慢网关。
	configRPCTimeout = 2 * time.Second
)

// Governor 聚合版本校验与功能开关所需的配置客户端、缓存与策略。
type Governor struct {
	config configv1.ConfigClient
	rdb    redis.UniversalClient
	cfg    config.VersionGovernanceConfig
	logger *zap.Logger

	verMu sync.Mutex
	// versionCache 按平台缓存客户端版本配置，过期后仍保留作为下游故障时的旧缓存。
	versionCache map[string]versionCacheEntry

	flagMu    sync.Mutex
	flagCache *flagCacheEntry
}

// versionCacheEntry 是本地版本配置缓存条目。
type versionCacheEntry struct {
	info    *configv1.ClientVersionInfo
	expires time.Time
}

// New 构造网关治理组件。configClient 或 rdb 可为 nil，此时对应能力降级但不影响网关启动。
func New(configClient configv1.ConfigClient, rdb redis.UniversalClient, cfg config.VersionGovernanceConfig, logger *zap.Logger) *Governor {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Governor{
		config:       configClient,
		rdb:          rdb,
		cfg:          cfg,
		logger:       logger,
		versionCache: map[string]versionCacheEntry{},
	}
}

// Enabled 返回网关版本治理与功能开关能力是否启用。
func (g *Governor) Enabled() bool {
	return g != nil && g.cfg.Enabled
}

// clientVersionCacheTTL 返回版本配置缓存周期，未配置或非法值回退默认 5s。
func (g *Governor) clientVersionCacheTTL() time.Duration {
	if g.cfg.ClientVersionCacheSeconds > 0 {
		return time.Duration(g.cfg.ClientVersionCacheSeconds) * time.Second
	}
	return defaultCacheTTL
}

// featureFlagCacheTTL 返回功能开关缓存周期，未配置或非法值回退默认 5s。
func (g *Governor) featureFlagCacheTTL() time.Duration {
	if g.cfg.FeatureFlagCacheSeconds > 0 {
		return time.Duration(g.cfg.FeatureFlagCacheSeconds) * time.Second
	}
	return defaultCacheTTL
}

// rpcContext 创建带短超时的下游配置查询上下文。
func rpcContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, configRPCTimeout)
}
