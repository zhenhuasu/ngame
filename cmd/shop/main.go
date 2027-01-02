// shop 服务入口：虚拟商品列表、购买下单（扣款+发货编排）、订单查询与后台补偿。
package main

import (
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/shop/repo"
	"ngame/internal/shop/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/shop.yaml", "config file path")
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

	// 通过 etcd 发现 wallet/config/player/inventory：
	// wallet 负责金币/钻石扣款，config 提供商品配置，player/inventory 负责发货。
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
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}

	// 订单发货后发布 shop.purchased，供任务/成就累计购买与消费进度。
	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	svc := service.New(
		r, rdb,
		walletv1.NewWalletClient(walletConn),
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		configv1.NewConfigClient(configConn),
		mq,
		idgen.NewSnowflake(idgen.NodeFromHost(9)),
		cfg.Shop,
		logger,
	)

	// 后台补偿：超时未扣款/未发货订单重试推进，多副本执行依赖幂等接口与条件更新
	compensateInterval := time.Duration(cfg.Shop.CompensateIntervalSec) * time.Second
	if compensateInterval <= 0 {
		compensateInterval = 10 * time.Second
	}
	rt.Workers.Every("shop-compensator", compensateInterval, false, svc.CompensateOnce)

	if err := node.ServeGRPC("shop", func(s *grpc.Server) {
		shopv1.RegisterShopServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
