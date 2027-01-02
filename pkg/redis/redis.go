// Package redis 负责初始化 Redis 客户端。
//
// 返回 UniversalClient，使业务代码在单实例、Sentinel 与 Cluster 模式间无感切换；
// 生产环境多 Region 部署时通过 redis.addrs 指向该 Region 的 Redis Cluster。
package redis

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"ngame/pkg/config"
)

// defaultPingTimeout 是启动探活的默认超时；配置了 dial_timeout_ms 时优先使用配置值。
const defaultPingTimeout = 3 * time.Second

// Open 建立 Redis 连接并做一次 Ping 探活。
//
// 优先级：Addrs 非空时按 MasterName 是否为空选择 Sentinel 或 Cluster；
// 否则使用单实例 Addr，保持本地开发配置兼容。
func Open(cfg config.RedisConfig) (redis.UniversalClient, error) {
	client := newUniversalClient(cfg)
	pingTimeout := defaultPingTimeout
	if cfg.DialTimeoutMS > 0 {
		pingTimeout = time.Duration(cfg.DialTimeoutMS) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// newUniversalClient 按配置构造 Redis 客户端（不做网络探活，便于单测检查选项）。
func newUniversalClient(cfg config.RedisConfig) redis.UniversalClient {
	switch {
	case len(cfg.Addrs) > 0 && cfg.MasterName != "":
		return redis.NewFailoverClient(failoverOptions(cfg))
	case len(cfg.Addrs) > 0:
		return redis.NewClusterClient(clusterOptions(cfg))
	default:
		return redis.NewClient(clientOptions(cfg))
	}
}

// clientOptions 构造单实例客户端选项，统一应用连接池与超时配置。
func clientOptions(cfg config.RedisConfig) *redis.Options {
	opt := &redis.Options{
		Addr:     cfg.Addr,
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.DB,
	}
	applyPoolOptions(cfg, &opt.PoolSize, &opt.MinIdleConns, &opt.DialTimeout, &opt.ReadTimeout, &opt.WriteTimeout)
	return opt
}

// failoverOptions 构造 Sentinel 客户端选项，统一应用连接池与超时配置。
func failoverOptions(cfg config.RedisConfig) *redis.FailoverOptions {
	opt := &redis.FailoverOptions{
		MasterName:    cfg.MasterName,
		SentinelAddrs: cfg.Addrs,
		Username:      cfg.Username,
		Password:      cfg.Password,
		DB:            cfg.DB,
	}
	applyPoolOptions(cfg, &opt.PoolSize, &opt.MinIdleConns, &opt.DialTimeout, &opt.ReadTimeout, &opt.WriteTimeout)
	return opt
}

// clusterOptions 构造 Cluster 客户端选项，连接池上限按单个集群节点生效。
func clusterOptions(cfg config.RedisConfig) *redis.ClusterOptions {
	opt := &redis.ClusterOptions{
		Addrs:    cfg.Addrs,
		Username: cfg.Username,
		Password: cfg.Password,
	}
	applyPoolOptions(cfg, &opt.PoolSize, &opt.MinIdleConns, &opt.DialTimeout, &opt.ReadTimeout, &opt.WriteTimeout)
	return opt
}

// applyPoolOptions 把非 0 配置写入 go-redis 选项；为 0 时保留库默认值，避免改变既有行为。
func applyPoolOptions(
	cfg config.RedisConfig,
	poolSize, minIdleConns *int,
	dialTimeout, readTimeout, writeTimeout *time.Duration,
) {
	if cfg.PoolSize > 0 {
		*poolSize = cfg.PoolSize
	}
	if cfg.MinIdleConns > 0 {
		*minIdleConns = cfg.MinIdleConns
	}
	if cfg.DialTimeoutMS > 0 {
		*dialTimeout = time.Duration(cfg.DialTimeoutMS) * time.Millisecond
	}
	if cfg.ReadTimeoutMS > 0 {
		*readTimeout = time.Duration(cfg.ReadTimeoutMS) * time.Millisecond
	}
	if cfg.WriteTimeoutMS > 0 {
		*writeTimeout = time.Duration(cfg.WriteTimeoutMS) * time.Millisecond
	}
}
