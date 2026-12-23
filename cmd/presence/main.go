// presence 服务入口：提供在线心跳与在线人数统计，状态仅落 Redis Cluster。
//
// 在线状态属于可丢失/可重建的非核心数据；心跳写入失败时服务降级放行，
// 后台聚合任务周期性把精确在线人数写入快照，查询接口读取快照返回。
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	presencev1 "ngame/api/gen/go/presence/v1"
	"ngame/internal/presence/service"
	"ngame/internal/presence/store"
	"ngame/pkg/app"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	zlog "ngame/pkg/log"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/presence.yaml", "config file path")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	logger, err := zlog.New(cfg.Log)
	if err != nil {
		log.Fatalf("init log: %v", err)
	}
	defer logger.Sync()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shutdownTracing, err := app.InitObservability(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("init observability", zap.Error(err))
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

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

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	reg, err := registry.Register(etcdCli, cfg.Env, "presence", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	presencev1.RegisterPresenceServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("presence started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("presence stopped")
}
