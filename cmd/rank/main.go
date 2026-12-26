// rank 服务入口：消费战斗结算事件更新排行榜，提供赛季榜查询与结算发奖。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"

	"go.uber.org/zap"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/rank/repo"
	"ngame/internal/rank/service"
	"ngame/internal/rank/store"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx"
	"ngame/pkg/idgen"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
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

	// 赛季配置、发奖幂等记录与历史榜快照位于 global keyspace；
	// rank 服务不拆双连接（global_dsn 为空时直接复用 mysql.dsn）。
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
		// 仅本地自动迁移环境写入默认赛季，避免生产凭空出现运营未配置的赛季；
		// 生产无赛季时 rank 会按兼容逻辑继续写旧 key。
		if err := r.SeedDefault(ctx); err != nil {
			logger.Fatal("seed default season", zap.Error(err))
		}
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
	registry.InitResolver(etcdCli)
	breaker := circuitbreaker.New(cfg.CircuitBreaker)

	// 赛季结算发奖依赖 player（经验）、wallet（金币/钻石）与 inventory（道具），
	// 连接使用 grpc.NewClient 延迟建连，下游暂时不可用时结算失败后由后台任务重试。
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
	walletConn, err := grpcx.Dial(registry.Target(cfg.Env, "wallet"), logger, breaker)
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}
	defer walletConn.Close()

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// 节点编号 8 分配给 rank 服务（避开 account=1/battle=3/payment=6/mail=7/shop=9），
	// 用于生成赛季 ID 与异常分数风控事件 ID。
	svc := service.New(r, store.New(rdb), rdb,
		idgen.NewSnowflake(idgen.NodeFromHost(8)),
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		walletv1.NewWalletClient(walletConn),
		mq, cfg.Rank, logger)
	if err := svc.LoadSeasons(ctx); err != nil {
		logger.Fatal("load seasons", zap.Error(err))
	}

	if err := mq.Subscribe(ctx, event.SubjectBattleSettled, "rank-settled", func(c context.Context, data []byte) error {
		var evt event.BattleSettled
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode battle.settled", zap.Error(err))
			return nil // 非法消息直接确认，避免无限重投
		}
		return svc.HandleSettled(c, evt)
	}); err != nil {
		logger.Fatal("subscribe battle.settled", zap.Error(err))
	}

	// 后台结算循环：按周期刷新赛季缓存并扫描到期赛季，多副本通过分布式锁选主。
	go svc.RunSettlement(ctx)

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
