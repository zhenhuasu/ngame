// mail 服务入口：邮件列表/已读/领附件、内部发件，并消费支付成功事件自动发到账邮件。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/mail/repo"
	"ngame/internal/mail/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/mail.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	// 全服邮件与公告位于 global keyspace；未配置 global_dsn 时复用玩家库连接（本地单库）。
	primaryDB, globalDB, err := app.OpenDualMySQL(cfg.MySQL, cfg.MySQL.GlobalDSN, func(primary, global *gorm.DB) error {
		return repo.NewWithGlobal(primary, global).AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.NewWithGlobal(primaryDB, globalDB)
	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	// 通过 etcd 发现并连接 player / inventory / wallet，用于领取邮件附件时发奖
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

	// 消息队列在构造服务前建立：领取邮件时若启用异步道具发放，需要发布 inventory 事件。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// 节点编号 7 分配给 mail 服务（避开 account=1/battle=3/payment=6/shop=9），
	// 全服邮件与公告使用雪花 ID，避免与个人 mail 自增 ID 冲突。
	svc := service.New(r,
		idgen.NewSnowflake(idgen.NodeFromHost(7)),
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		walletv1.NewWalletClient(walletConn),
		mq, rdb, cfg.Cache, cfg.Mail, logger)

	// 过期全服邮件领取状态清理：默认关闭（retention.global_mail_claim_days=0），
	// 启用后按保留天数删除已过期邮件的 claim 行，释放 player_sharded 空间。
	if cfg.Retention.GlobalMailClaimDays > 0 {
		retentionDays := cfg.Retention.GlobalMailClaimDays
		rt.Workers.Every("mail-expired-claim-cleanup", 10*time.Minute, true,
			func(c context.Context) error {
				_, err := svc.CleanupExpiredClaimsOnce(c, retentionDays)
				return err
			})
	}

	// 消费支付成功事件并发送到账邮件，按 order_id 去重保证幂等
	if err := broker.SubscribeJSON(ctx, mq, event.SubjectPaymentSuccess, "mail-payment", logger,
		func(c context.Context, evt event.PaymentSucceeded) error {
			if evt.OrderID == "" || evt.PlayerID <= 0 {
				return nil
			}
			key := "evt:payment_succeeded:" + evt.OrderID
			exists, err := rdb.Exists(c, key).Result()
			if err != nil {
				return err
			}
			if exists > 0 {
				return nil
			}
			// 金币已在支付回调时直接入账 wallet，本邮件只发放附赠道具；
			// biz_id 使用 payment:<orderID> 保证事件重投不会重复发件。
			if _, err := svc.SendMail(c, &mailv1.SendMailRequest{
				PlayerId:  evt.PlayerID,
				Title:     "充值到账",
				Content:   fmt.Sprintf("订单 %s 支付成功，金币已直接到账，附赠道具请领取本邮件。", evt.OrderID),
				ItemId:    evt.ItemID,
				ItemCount: evt.ItemCount,
				BizId:     "payment:" + evt.OrderID,
			}); err != nil {
				return err
			}
			if err := rdb.Set(c, key, 1, 7*24*time.Hour).Err(); err != nil {
				logger.Error("mark payment mail sent", zap.String("order_id", evt.OrderID), zap.Error(err))
			}
			return nil
		}); err != nil {
		logger.Fatal("subscribe payment.succeeded", zap.Error(err))
	}

	if err := node.ServeGRPC("mail", func(s *grpc.Server) {
		mailv1.RegisterMailServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
