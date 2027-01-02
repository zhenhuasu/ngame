// inventory 服务入口：玩家道具背包与防御塔解锁查询，带 Redis 缓存。
package main

import (
	"context"
	"flag"
	"log"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/inventory/repo"
	"ngame/internal/inventory/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/inventory.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	db, err := app.OpenMySQL(cfg.MySQL, func(db *gorm.DB) error {
		return repo.New(db).AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(db)
	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	// 通过 etcd 发现 wallet/config/player：塔升级扣费走 wallet 账本，
	// config 提供塔/道具配置，player 负责道具使用后的货币与经验发放。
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
	playerConn, err := node.Dial("player")
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}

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
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectInventoryGrantRequested, "inventory-grant", logger,
		func(c context.Context, evt event.InventoryGrantRequested) error {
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

	if err := node.ServeGRPC("inventory", func(s *grpc.Server) {
		inventoryv1.RegisterInventoryServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
