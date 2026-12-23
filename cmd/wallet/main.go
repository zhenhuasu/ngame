// wallet 服务入口：金币强一致账本（余额查询、幂等入账/扣减）。
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/wallet/repo"
	"ngame/internal/wallet/service"
	"ngame/pkg/app"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	zlog "ngame/pkg/log"
	"ngame/pkg/maintenance"
	"ngame/pkg/mysql"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/wallet.yaml", "config file path")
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

	// node 编号 7 分配给 wallet 服务，避免与其他服务生成相同雪花 ID
	svc := service.New(r, logger)

	// 金币流水保留策略：默认 0 不清理。账本是幂等去重依据，启用前必须先归档并
	// 确认保留时长大于业务幂等窗口，否则历史 biz_id 重放可能重复入账。
	maintenance.Run(ctx, db, []maintenance.Task{
		{
			Name:       "gold_ledger",
			Table:      "gold_ledger",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.LedgerDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
	}, logger)

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	reg, err := registry.Register(etcdCli, cfg.Env, "wallet", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	walletv1.RegisterWalletServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("wallet started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("wallet stopped")
}
