// battle 服务入口：开局下发 seed、结算重放校验、发布结算事件。
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/battle/repo"
	"ngame/internal/battle/service"
	"ngame/internal/battle/state"
	"ngame/pkg/app"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	"ngame/pkg/idgen"
	"ngame/pkg/registry"

	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/natsx"
	"ngame/pkg/outbox"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/battle.yaml", "config file path")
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
	if err := r.AutoMigrate(); err != nil {
		logger.Fatal("migrate", zap.Error(err))
	}

	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	// 注册 etcd resolver，用于通过服务名发现 config 服务
	registry.InitResolver(etcdCli)
	breaker := circuitbreaker.New(cfg.CircuitBreaker)
	cfgConn, err := grpcx.Dial(registry.Target(cfg.Env, "config"), logger, breaker)
	if err != nil {
		logger.Fatal("dial config", zap.Error(err))
	}
	defer cfgConn.Close()
	configCli := configv1.NewConfigClient(cfgConn)

	natsCli, err := natsx.Connect(ctx, cfg.NATS.URL, cfg.NATS.Stream)
	if err != nil {
		logger.Fatal("connect nats", zap.Error(err))
	}
	defer natsCli.Close()

	// 本地消息表：战斗结算状态确认后先落 outbox，再由 relay 至少一次投递，
	// 避免结算成功但奖励事件丢失；消费端按 battle_id 幂等。
	outboxStore := outbox.NewStore(db)
	if err := outboxStore.AutoMigrate(); err != nil {
		logger.Fatal("migrate outbox", zap.Error(err))
	}
	svc := service.New(state.NewStore(rdb), r, configCli, natsCli, outboxStore,
		idgen.NewSnowflake(idgen.NodeFromHost(3)), cfg.Battle, logger)

	// 后台 relay：轮询 outbox 并投递到 NATS，多副本间通过 SKIP LOCKED 抢占
	outbox.Run(ctx, outboxStore, func(c context.Context, subject string, payload []byte) error {
		return natsCli.Publish(c, subject, payload)
	}, time.Duration(cfg.Outbox.PollIntervalMs)*time.Millisecond, cfg.Outbox.BatchSize, logger)

	reg, err := registry.Register(etcdCli, cfg.Env, "battle", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	battlev1.RegisterBattleServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("battle started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("battle stopped")
}
