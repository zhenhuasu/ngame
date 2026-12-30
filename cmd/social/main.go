// social 服务入口：好友/体力互赠、公会、助战、聊天短轮询与 Boss 玩法。
//
// 社交属于非核心链路：各下游客户端调用失败时业务层降级（列表返回空/无加成/延迟重试），
// 不阻塞登录、战斗与支付主流程。
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/repo"
	"ngame/internal/social/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/social.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	// 社交业务表统一落在 global keyspace（mysql.global_dsn，空时回退主库），
	// 避免好友/公会/聊天/Boss 跨玩家查询产生分布式事务。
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
	accountConn, err := node.Dial("account")
	if err != nil {
		logger.Fatal("dial account", zap.Error(err))
	}
	adminConn, err := node.Dial("admin")
	if err != nil {
		logger.Fatal("dial admin", zap.Error(err))
	}
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}

	// 消息队列：消费 battle.settled，仅 verified=true 且带 boss_id 的事件累计 Boss 伤害。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	svc := service.New(
		r, rdb,
		idgen.NewSnowflake(idgen.NodeFromHost(11)),
		walletv1.NewWalletClient(walletConn),
		configv1.NewConfigClient(configConn),
		battlev1.NewBattleClient(battleConn),
		playerv1.NewPlayerClient(playerConn),
		accountv1.NewAccountClient(accountConn),
		adminv1.NewAdminClient(adminConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		mq,
		cfg.Social,
		logger,
	)

	if err := broker.SubscribeJSON(ctx, mq, event.SubjectBattleSettled, "social-boss-damage", logger,
		func(c context.Context, evt event.BattleSettled) error {
			return svc.HandleBattleSettled(c, evt)
		}); err != nil {
		logger.Fatal("subscribe battle.settled", zap.Error(err))
	}

	// 后台维护：到期/零血 Boss 结算、失败奖励重试与过期聊天清理。
	interval := time.Duration(cfg.Social.BossSettleIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				svc.RunBossSettlementOnce(ctx)
			}
		}
	}()

	if err := node.ServeGRPC("social", func(s *grpc.Server) {
		socialv1.RegisterSocialServer(s, svc)
	}, rt.Cancel); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
