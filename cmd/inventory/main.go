// inventory 服务入口：玩家道具背包与防御塔解锁查询，带 Redis 缓存。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/inventory/repo"
	"ngame/internal/inventory/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/inventory.yaml", "config file path")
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
	// 通过 etcd 发现 wallet/config/player：塔升级扣费走 wallet 账本，
	// config 提供塔/道具配置，player 负责道具使用后的货币与经验发放。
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

	svc := service.New(r, rdb,
		walletv1.NewWalletClient(walletConn),
		configv1.NewConfigClient(configConn),
		playerv1.NewPlayerClient(playerConn),
		logger)

	// 订阅最终一致道具发放事件（如异步邮件附件），按 biz_id 幂等写入背包流水。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()
	if err := mq.Subscribe(ctx, event.SubjectInventoryGrantRequested, "inventory-grant", func(c context.Context, data []byte) error {
		var evt event.InventoryGrantRequested
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode inventory.grant_requested", zap.Error(err))
			return nil // 非法消息直接确认，避免无限重投
		}
		if evt.PlayerID <= 0 || evt.ItemID <= 0 || evt.Count <= 0 || evt.BizID == "" {
			logger.Warn("ignore invalid inventory.grant_requested",
				zap.Int64("player_id", evt.PlayerID), zap.String("biz_id", evt.BizID))
			return nil
		}
		_, err := svc.AddItem(c, &inventoryv1.AddItemRequest{
			PlayerId: evt.PlayerID,
			ItemId:   evt.ItemID,
			Count:    evt.Count,
			BizId:    evt.BizID,
		})
		return err
	}); err != nil {
		logger.Fatal("subscribe inventory.grant_requested", zap.Error(err))
	}

	reg, err := registry.Register(etcdCli, cfg.Env, "inventory", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	inventoryv1.RegisterInventoryServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("inventory started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("inventory stopped")
}
