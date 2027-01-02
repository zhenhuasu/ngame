// player 服务入口：玩家资料、发奖、关卡进度，并消费战斗结算事件。
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/player/repo"
	"ngame/internal/player/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/player.yaml", "config file path")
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

	// 通过 etcd 发现 wallet/config/inventory：wallet 负责金币与钻石入账，
	// config 提供关卡目录与奖励配置，inventory 负责奖励道具发放。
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
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}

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
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectBattleSettled, "player-settled", logger,
		func(c context.Context, evt event.BattleSettled) error {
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
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectPaymentSuccess, "player-payment", logger,
		func(c context.Context, evt event.PaymentSucceeded) error {
			return svc.HandlePaymentSucceeded(c, evt)
		}); err != nil {
		logger.Fatal("subscribe payment.succeeded", zap.Error(err))
	}
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectShopPurchased, "player-shop-purchased", logger,
		func(c context.Context, evt event.ShopPurchased) error {
			return svc.HandleShopPurchased(c, evt)
		}); err != nil {
		logger.Fatal("subscribe shop.purchased", zap.Error(err))
	}
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectPlayerLogin, "player-login", logger,
		func(c context.Context, evt event.PlayerLogin) error {
			return svc.HandlePlayerLogin(c, evt)
		}); err != nil {
		logger.Fatal("subscribe player.login", zap.Error(err))
	}

	if err := node.ServeGRPC("player", func(s *grpc.Server) {
		playerv1.RegisterPlayerServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
