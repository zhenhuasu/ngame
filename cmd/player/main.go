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

	// 通过 etcd 发现 wallet，用于金币奖励入账与资料余额展示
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

	svc := service.New(r, rdb, walletv1.NewWalletClient(walletConn), cfg.Cache, logger)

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
