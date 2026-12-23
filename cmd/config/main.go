// config 服务入口：加载关卡配置并提供 gRPC 下发。
package main

import (
	"context"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/repo"
	"ngame/internal/config/service"
	"ngame/pkg/app"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/config.yaml", "config file path")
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

	db, err := mysql.Open(cfg.MySQL)
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(db)
	// Vitess/生产环境由 SQL 迁移管理 schema，只有本地或显式开启时才自动迁移。
	if cfg.MySQL.AutoMigrateEnabled() {
		if err := r.AutoMigrate(); err != nil {
			logger.Fatal("migrate", zap.Error(err))
		}
	}
	if err := r.SeedDefault(ctx); err != nil {
		logger.Fatal("seed default stage", zap.Error(err))
	}

	svc := service.New(r, logger)
	if err := svc.Load(ctx); err != nil {
		logger.Fatal("load config", zap.Error(err))
	}

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	reg, err := registry.Register(etcdCli, cfg.Env, "config", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	configv1.RegisterConfigServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("config started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	srv.GracefulStop()
	logger.Info("config stopped")
}
