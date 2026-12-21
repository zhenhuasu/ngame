// rank 服务入口：消费战斗结算事件更新排行榜，并提供排行查询。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/internal/rank/service"
	"ngame/pkg/app"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx"
	zlog "ngame/pkg/log"
	"ngame/pkg/natsx"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/rank.yaml", "config file path")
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
	svc := service.New(rdb, logger)

	natsCli, err := natsx.Connect(ctx, cfg.NATS.URL, cfg.NATS.Stream)
	if err != nil {
		logger.Fatal("connect nats", zap.Error(err))
	}
	defer natsCli.Close()
	if err := natsCli.Subscribe(ctx, event.SubjectBattleSettled, "rank-settled", func(c context.Context, data []byte) error {
		var evt event.BattleSettled
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode battle.settled", zap.Error(err))
			return nil
		}
		return svc.HandleSettled(c, evt)
	}); err != nil {
		logger.Fatal("subscribe nats", zap.Error(err))
	}

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	reg, err := registry.Register(etcdCli, cfg.Env, "rank", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	rankv1.RegisterRankServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("rank started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("rank stopped")
}
