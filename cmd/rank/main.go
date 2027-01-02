// rank 服务入口：消费战斗结算事件更新排行榜，提供赛季榜查询与结算发奖。
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/rank/repo"
	"ngame/internal/rank/service"
	"ngame/internal/rank/store"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/rank.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	// 赛季配置、发奖幂等记录与历史榜快照位于 global keyspace；
	// rank 服务不拆双连接（global_dsn 为空时直接复用 mysql.dsn）。
	db, err := app.OpenMySQL(cfg.MySQL, func(db *gorm.DB) error {
		r := repo.New(db)
		if err := r.AutoMigrate(); err != nil {
			return err
		}
		// 仅本地自动迁移环境写入默认赛季，避免生产凭空出现运营未配置的赛季；
		// 生产无赛季时 rank 会按兼容逻辑继续写旧 key。
		return r.SeedDefault(ctx)
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(db)

	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	// 赛季结算发奖依赖 player（经验）、wallet（金币/钻石）与 inventory（道具），
	// 连接使用 grpc.NewClient 延迟建连，下游暂时不可用时结算失败后由后台任务重试。
	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()
	playerConn, err := node.Dial("player")
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	walletConn, err := node.Dial("wallet")
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}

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

	if err := broker.SubscribeJSON(ctx, mq, event.SubjectBattleSettled, "rank-settled", logger,
		func(c context.Context, evt event.BattleSettled) error {
			return svc.HandleSettled(c, evt)
		}); err != nil {
		logger.Fatal("subscribe battle.settled", zap.Error(err))
	}

	// 后台结算循环：按周期刷新赛季缓存并扫描到期赛季，多副本通过分布式锁选主。
	settleInterval := time.Duration(cfg.Rank.SettlementIntervalSeconds) * time.Second
	if settleInterval <= 0 {
		settleInterval = 5 * time.Second
	}
	rt.Workers.Every("rank-settlement", settleInterval, true, svc.SettleOnce)

	if err := node.ServeGRPC("rank", func(s *grpc.Server) {
		rankv1.RegisterRankServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
