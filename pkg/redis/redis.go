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

// Open 建立 Redis 连接并做一次 Ping 探活。
//
// 优先级：Addrs 非空时按 MasterName 是否为空选择 Sentinel 或 Cluster；
// 否则使用单实例 Addr，保持本地开发配置兼容。
func Open(cfg config.RedisConfig) (redis.UniversalClient, error) {
	var client redis.UniversalClient
	switch {
	case len(cfg.Addrs) > 0 && cfg.MasterName != "":
		client = redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:    cfg.MasterName,
			SentinelAddrs: cfg.Addrs,
			Username:      cfg.Username,
			Password:      cfg.Password,
			DB:            cfg.DB,
		})
	case len(cfg.Addrs) > 0:
		client = redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:    cfg.Addrs,
			Username: cfg.Username,
			Password: cfg.Password,
		})
	default:
		client = redis.NewClient(&redis.Options{
			Addr:     cfg.Addr,
			Username: cfg.Username,
			Password: cfg.Password,
			DB:       cfg.DB,
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}
