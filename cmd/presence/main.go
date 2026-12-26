// presence 服务入口：提供在线心跳与在线人数统计，状态仅落 Redis Cluster。
//
// 在线状态属于可丢失/可重建的非核心数据；心跳写入失败时服务降级放行，
// 后台聚合任务周期性把精确在线人数写入快照，查询接口读取快照返回。
package main

import (
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	presencev1 "ngame/api/gen/go/presence/v1"
	"ngame/internal/presence/service"
	"ngame/internal/presence/store"
	"ngame/pkg/app"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/presence.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}
	defer rdb.Close()

	st := store.New(
		rdb,
		cfg.Presence.ShardCount,
		time.Duration(cfg.Presence.HeartbeatTTLSeconds)*time.Second,
		time.Duration(cfg.Presence.SnapshotTTLSeconds)*time.Second,
	)
	svc := service.New(st, cfg.Presence, logger)
	// 后台聚合/快照刷新与 gRPC 服务并行运行，进程退出时由 ctx 取消。
	go svc.Run(ctx)

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	if err := node.ServeGRPC("presence", func(s *grpc.Server) {
		presencev1.RegisterPresenceServer(s, svc)
	}, rt.Cancel); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
