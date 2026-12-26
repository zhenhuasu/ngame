// mail 服务入口：邮件列表/已读/领附件、内部发件，并消费支付成功事件自动发到账邮件。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"time"

	"go.uber.org/zap"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/mail/repo"
	"ngame/internal/mail/service"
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
	cfgPath := flag.String("config", "configs/local/mail.yaml", "config file path")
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
	// 全服邮件与公告位于 global keyspace；未配置 global_dsn 时复用玩家库连接（本地单库）。
	globalDB := db
	if cfg.MySQL.GlobalDSN != "" {
		gcfg := config.MySQLConfig{
			DSN:         cfg.MySQL.GlobalDSN,
			MaxOpen:     cfg.MySQL.MaxOpen,
			MaxIdle:     cfg.MySQL.MaxIdle,
			MaxLifetime: cfg.MySQL.MaxLifetime,
		}
		globalDB, err = mysql.Open(gcfg)
		if err != nil {
			logger.Fatal("open global mysql", zap.Error(err))
		}
	}
	r := repo.NewWithGlobal(db, globalDB)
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

	// 通过 etcd 发现并连接 player / inventory，用于领取邮件附件时发奖
	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	registry.InitResolver(etcdCli)
	breaker := circuitbreaker.New(cfg.CircuitBreaker)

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
	go svc.RunExpiredClaimCleanup(ctx, cfg.Retention.GlobalMailClaimDays, 0, logger)

	// 消费支付成功事件并发送到账邮件，按 order_id 去重保证幂等
	if err := mq.Subscribe(ctx, event.SubjectPaymentSuccess, "mail-payment", func(c context.Context, data []byte) error {
		var evt event.PaymentSucceeded
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode payment.succeeded", zap.Error(err))
			return nil // 非法消息直接确认，避免无限重投
		}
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

	reg, err := registry.Register(etcdCli, cfg.Env, "mail", cfg.GRPCAddr, cfg.Etcd.TTL)
	if err != nil {
		logger.Fatal("register service", zap.Error(err))
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		logger.Fatal("listen", zap.Error(err))
	}
	srv := grpcx.NewServer(logger)
	mailv1.RegisterMailServer(srv, svc)
	go func() {
		if err := srv.Serve(lis); err != nil {
			logger.Error("grpc serve", zap.Error(err))
		}
	}()
	logger.Info("mail started", zap.String("addr", cfg.GRPCAddr))

	app.WaitForSignal()
	cancel()
	srv.GracefulStop()
	logger.Info("mail stopped")
}
