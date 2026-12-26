// account 服务入口：游客/账号登录注册，签发 JWT。
package main

import (
	"context"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/internal/account/repo"
	"ngame/internal/account/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	"ngame/pkg/idgen"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/account.yaml", "config file path")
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

	// 登录成功事件用于任务/活动进度，失败只降级不影响登录。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// Redis 用于登出时主动删除网关会话版本缓存，使旧 token 尽快在全集群失效。
	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}
	defer rdb.Close()

	// node 编号 1 分配给 account 服务，其他服务使用各自编号避免 ID 冲突
	svc := service.New(r, idgen.NewSnowflake(idgen.NodeFromHost(1)), cfg.JWT, cfg.Region, mq, rdb, logger)

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()

	reg, err := registry.Register(etcdCli, cfg.Env, "account", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	accountv1.RegisterAccountServer(srv, svc)

	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("account started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	srv.GracefulStop()
	logger.Info("account stopped")
}
