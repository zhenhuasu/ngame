// shop 服务入口：虚拟商品列表、购买下单（扣款+发货编排）、订单查询与后台补偿。
package main

import (
	"context"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/shop/repo"
	"ngame/internal/shop/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	"ngame/pkg/idgen"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/shop.yaml", "config file path")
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
	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	// 通过 etcd 发现 wallet/config/player/inventory：
	// wallet 负责金币/钻石扣款，config 提供商品配置，player/inventory 负责发货。
	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	registry.InitResolver(etcdCli)
	breaker := circuitbreaker.New(cfg.CircuitBreaker)

	walletConn, err := grpcx.Dial(registry.Target(cfg.Env, "wallet"), logger, breaker)
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}
	defer walletConn.Close()
	configConn, err := grpcx.Dial(registry.Target(cfg.Env, "config"), logger, breaker)
	if err != nil {
		logger.Fatal("dial config", zap.Error(err))
	}
	defer configConn.Close()
	playerConn, err := grpcx.Dial(registry.Target(cfg.Env, "player"), logger, breaker)
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}
	defer playerConn.Close()
	inventoryConn, err := grpcx.Dial(registry.Target(cfg.Env, "inventory"), logger, breaker)
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	defer inventoryConn.Close()

	// 订单发货后发布 shop.purchased，供任务/成就累计购买与消费进度。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	svc := service.New(
		r, rdb,
		walletv1.NewWalletClient(walletConn),
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		configv1.NewConfigClient(configConn),
		mq,
		idgen.NewSnowflake(idgen.NodeFromHost(9)),
		cfg.Shop,
		logger,
	)

	// 后台补偿：超时未扣款/未发货订单重试推进，多副本执行依赖幂等接口与条件更新
	go svc.RunCompensator(ctx)

	reg, err := registry.Register(etcdCli, cfg.Env, "shop", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	shopv1.RegisterShopServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("shop started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("shop stopped")
}
