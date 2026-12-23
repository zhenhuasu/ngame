// payment 服务入口：订单创建、渠道回调验签与幂等、支付成功事件发布。
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	paymentv1 "ngame/api/gen/go/payment/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/payment/channel"
	"ngame/internal/payment/repo"
	"ngame/internal/payment/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	"ngame/pkg/idgen"
	zlog "ngame/pkg/log"
	"ngame/pkg/maintenance"
	"ngame/pkg/mysql"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/payment.yaml", "config file path")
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

	// 渠道按配置选择；目前仅实现 mock，后续接入真实渠道在这里扩展工厂
	var ch channel.Channel
	switch cfg.Payment.Channel {
	case "", "mock":
		ch = channel.NewMock(cfg.Payment.MockSecret)
	default:
		logger.Fatal("unsupported payment channel", zap.String("channel", cfg.Payment.Channel))
	}

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// 通过 etcd 发现 wallet，支付成功后直接幂等入账金币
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

	svc := service.New(r, ch, mq, idgen.NewSnowflake(idgen.NodeFromHost(6)),
		walletv1.NewWalletClient(walletConn), logger)

	// 过期支付回调原文分批清理（默认 0 表示禁用）
	maintenance.Run(ctx, db, []maintenance.Task{
		{
			Name:       "payment_callback",
			Table:      "payment_callback",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.PaymentCallbackDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
	}, logger)

	reg, err := registry.Register(etcdCli, cfg.Env, "payment", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	paymentv1.RegisterPaymentServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("payment started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("payment stopped")
}
