// Package redis 负责初始化 Redis 客户端。
package redis

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

	"ngame/pkg/config"
)

// Open 建立 Redis 连接并做一次 Ping 探活。
func Open(cfg config.RedisConfig) (*redis.Client, error) {
	client := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	return client, nil
}
