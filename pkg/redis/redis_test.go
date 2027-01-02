package redis

import (
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"ngame/pkg/config"
)

// TestNewUniversalClientAppliesPoolAndTimeout 验证单实例/Sentinel/Cluster 三种模式都应用连接池与超时配置。
func TestNewUniversalClientAppliesPoolAndTimeout(t *testing.T) {
	cfg := config.RedisConfig{
		Addr:           "127.0.0.1:6379",
		Addrs:          []string{"127.0.0.1:7000", "127.0.0.1:7001"},
		MasterName:     "mymaster",
		PoolSize:       17,
		MinIdleConns:   3,
		DialTimeoutMS:  1500,
		ReadTimeoutMS:  800,
		WriteTimeoutMS: 900,
	}

	single, ok := newUniversalClient(config.RedisConfig{
		Addr: cfg.Addr, PoolSize: cfg.PoolSize, MinIdleConns: cfg.MinIdleConns,
		DialTimeoutMS: cfg.DialTimeoutMS, ReadTimeoutMS: cfg.ReadTimeoutMS, WriteTimeoutMS: cfg.WriteTimeoutMS,
	}).(*goredis.Client)
	if !ok {
		t.Fatal("single client type unexpected")
	}
	assertPool(t, single.Options().PoolSize, single.Options().MinIdleConns,
		single.Options().DialTimeout, single.Options().ReadTimeout, single.Options().WriteTimeout, cfg)

	sentinel, ok := newUniversalClient(cfg).(*goredis.Client)
	if !ok {
		t.Fatal("sentinel client type unexpected")
	}
	assertPool(t, sentinel.Options().PoolSize, sentinel.Options().MinIdleConns,
		sentinel.Options().DialTimeout, sentinel.Options().ReadTimeout, sentinel.Options().WriteTimeout, cfg)

	clusterCfg := cfg
	clusterCfg.MasterName = ""
	cluster, ok := newUniversalClient(clusterCfg).(*goredis.ClusterClient)
	if !ok {
		t.Fatal("cluster client type unexpected")
	}
	opts := cluster.Options()
	assertPool(t, opts.PoolSize, opts.MinIdleConns, opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout, cfg)
}

// assertPool 统一断言池参数与超时值。go-redis 会在内部对超时做微调，因此使用精确的 time.Duration 断言。
func assertPool(t *testing.T, poolSize, minIdle int, dial, read, write time.Duration, cfg config.RedisConfig) {
	t.Helper()
	if poolSize != cfg.PoolSize || minIdle != cfg.MinIdleConns {
		t.Fatalf("pool mismatch: size=%d idle=%d", poolSize, minIdle)
	}
	if dial != time.Duration(cfg.DialTimeoutMS)*time.Millisecond ||
		read != time.Duration(cfg.ReadTimeoutMS)*time.Millisecond ||
		write != time.Duration(cfg.WriteTimeoutMS)*time.Millisecond {
		t.Fatalf("timeouts mismatch: dial=%v read=%v write=%v", dial, read, write)
	}
}
