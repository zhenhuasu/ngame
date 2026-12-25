// player 服务入口：玩家资料、发奖、关卡进度，并消费战斗结算事件。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/player/repo"
	"ngame/internal/player/service"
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
	cfgPath := flag.String("config", "configs/local/player.yaml", "config file path")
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

	// 通过 etcd 发现 wallet/config/inventory：wallet 负责金币与钻石入账，
	// config 提供关卡目录与奖励配置，inventory 负责奖励道具发放。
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
	inventoryConn, err := grpcx.Dial(registry.Target(cfg.Env, "inventory"), logger, breaker)
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	defer inventoryConn.Close()

	svc := service.New(r, rdb,
		walletv1.NewWalletClient(walletConn),
		configv1.NewConfigClient(configConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		cfg.Cache, logger)

	// 消息队列：消费战斗结算事件，按 battle_id 去重保证幂等
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()
	if err := mq.Subscribe(ctx, event.SubjectBattleSettled, "player-settled", func(c context.Context, data []byte) error {
		var evt event.BattleSettled
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode battle.settled", zap.Error(err))
			return nil // 非法消息直接确认，避免无限重投
		}
		// 先检查是否已处理；处理成功后才写标记，
		// 避免处理失败时消息重投却被误判为已处理导致奖励丢失。
		key := "evt:battle_settled:" + evt.BattleID
		exists, err := rdb.Exists(c, key).Result()
		if err != nil {
			return err
		}
		if exists > 0 {
			return nil
		}
		if err := svc.HandleSettled(c, evt); err != nil {
			return err
		}
		if err := rdb.Set(c, key, 1, 24*time.Hour).Err(); err != nil {
			logger.Error("mark battle settled handled", zap.String("battle_id", evt.BattleID), zap.Error(err))
		}
		return nil
	}); err != nil {
		logger.Fatal("subscribe battle.settled", zap.Error(err))
	}
	if err := mq.Subscribe(ctx, event.SubjectPaymentSuccess, "player-payment", func(c context.Context, data []byte) error {
		var evt event.PaymentSucceeded
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode payment.succeeded", zap.Error(err))
			return nil
		}
		return svc.HandlePaymentSucceeded(c, evt)
	}); err != nil {
		logger.Fatal("subscribe payment.succeeded", zap.Error(err))
	}
	if err := mq.Subscribe(ctx, event.SubjectShopPurchased, "player-shop-purchased", func(c context.Context, data []byte) error {
		var evt event.ShopPurchased
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode shop.purchased", zap.Error(err))
			return nil
		}
		return svc.HandleShopPurchased(c, evt)
	}); err != nil {
		logger.Fatal("subscribe shop.purchased", zap.Error(err))
	}
	if err := mq.Subscribe(ctx, event.SubjectPlayerLogin, "player-login", func(c context.Context, data []byte) error {
		var evt event.PlayerLogin
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode player.login", zap.Error(err))
			return nil
		}
		return svc.HandlePlayerLogin(c, evt)
	}); err != nil {
		logger.Fatal("subscribe player.login", zap.Error(err))
	}

	reg, err := registry.Register(etcdCli, cfg.Env, "player", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	playerv1.RegisterPlayerServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("player started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("player stopped")
}
