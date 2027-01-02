// payment 服务入口：订单创建、渠道回调验签与幂等、支付成功事件发布。
package main

import (
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	paymentv1 "ngame/api/gen/go/payment/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/payment/channel"
	"ngame/internal/payment/repo"
	"ngame/internal/payment/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/idgen"
	"ngame/pkg/maintenance"
)

func main() {
	cfgPath := flag.String("config", "configs/local/payment.yaml", "config file path")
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

	// 渠道按配置选择；目前仅实现 mock，后续接入真实渠道在这里扩展工厂
	var ch channel.Channel
	switch cfg.Payment.Channel {
	case "", "mock":
		ch = channel.NewMock(cfg.Payment.MockSecret)
	default:
		logger.Fatal("unsupported payment channel", zap.String("channel", cfg.Payment.Channel))
	}

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// 通过 etcd 发现 wallet，支付成功后直接幂等入账金币
	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()
	walletConn, err := node.Dial("wallet")
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}

	svc := service.New(r, ch, mq, idgen.NewSnowflake(idgen.NodeFromHost(6)),
		walletv1.NewWalletClient(walletConn), logger)

	// 过期支付回调原文分批清理（默认 0 表示禁用）
	maintenance.Run(ctx, db, []maintenance.Task{
		{
			Name:       "payment_callback",
			Table:      "payment_callback",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.PaymentCallbackDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
	}, logger)

	if err := node.ServeGRPC("payment", func(s *grpc.Server) {
		paymentv1.RegisterPaymentServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
