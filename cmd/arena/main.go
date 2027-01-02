// arena 服务入口：异步竞技场（真实阵容攻防、赛季积分与结算发奖）。
//
// 竞技场战斗由 battle 强制完整重放并发布 arena.challenge_settled，
// 本服务以 durable consumer 消费并幂等更新挑战结果、积分、战报与 Redis ZSet；
// 防守阵容塔等级以 inventory 真实库存为准，资金/道具发奖复用 wallet/player/inventory 幂等接口。
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/arena/repo"
	"ngame/internal/arena/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/arena.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	// 竞技场业务表统一落在 global keyspace（mysql.global_dsn，空时回退主库），
	// 避免跨玩家挑战/战报/赛季榜查询产生分布式事务。
	_, globalDB, err := app.OpenDualMySQL(cfg.MySQL, cfg.MySQL.GlobalDSN, func(_, global *gorm.DB) error {
		return repo.New(global).AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(globalDB)

	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()
	walletConn, err := node.Dial("wallet")
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}
	configConn, err := node.Dial("config")
	if err != nil {
		logger.Fatal("dial config", zap.Error(err))
	}
	battleConn, err := node.Dial("battle")
	if err != nil {
		logger.Fatal("dial battle", zap.Error(err))
	}
	playerConn, err := node.Dial("player")
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	adminConn, err := node.Dial("admin")
	if err != nil {
		logger.Fatal("dial admin", zap.Error(err))
	}

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	svc := service.New(
		r, rdb,
		idgen.NewSnowflake(idgen.NodeFromHost(12)),
		walletv1.NewWalletClient(walletConn),
		configv1.NewConfigClient(configConn),
		battlev1.NewBattleClient(battleConn),
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		adminv1.NewAdminClient(adminConn),
		mq,
		cfg.Arena,
		logger,
	)

	// durable consumer：消费 battle 发布的竞技场专用结算事件，异步幂等更新积分/战报/排行。
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectArenaChallengeSettled, "arena-challenge-settled", logger,
		func(c context.Context, evt event.ArenaChallengeSettled) error {
			return svc.HandleChallengeSettled(c, evt)
		}); err != nil {
		logger.Fatal("subscribe arena.challenge_settled", zap.Error(err))
	}

	// 后台赛季结算与失败奖励重试：交由 WorkerGroup 统一取消与等待，退出时不会截断在途事务。
	settleInterval := time.Duration(cfg.Arena.SettlementIntervalSeconds) * time.Second
	if settleInterval <= 0 {
		settleInterval = 5 * time.Second
	}
	rt.Workers.Every("arena-settlement", settleInterval, true, svc.SettleDueOnce)

	logger.Info("arena service initialized",
		zap.Int("settlement_interval_seconds", cfg.Arena.SettlementIntervalSeconds))

	if err := node.ServeGRPC("arena", func(s *grpc.Server) {
		arenav1.RegisterArenaServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
