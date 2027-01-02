// admin 服务入口：GM 后台玩家总览聚合、发奖/发邮件、账号控制与审计落库。
package main

import (
	"flag"
	"log"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/admin/repo"
	"ngame/internal/admin/service"
	"ngame/pkg/app"
)

func main() {
	cfgPath := flag.String("config", "configs/local/admin.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger := rt.Cfg, rt.Logger

	// 总览只读跨库查询：primary 指向玩家分片库，global 指向账号/充值订单/审计表所在 global keyspace。
	// 本地单库未配置 global_dsn 时两者复用同一连接。
	primaryDB, globalDB, err := app.OpenDualMySQL(cfg.MySQL, cfg.MySQL.GlobalDSN, func(primary, global *gorm.DB) error {
		return repo.New(primary, global).AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(primaryDB, globalDB)

	// 领域写操作通过 etcd 发现并调用下游服务，保持账号/钱包/邮件/背包的领域边界与幂等语义。
	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	accountConn, err := node.Dial("account")
	if err != nil {
		logger.Fatal("dial account", zap.Error(err))
	}
	playerConn, err := node.Dial("player")
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}
	walletConn, err := node.Dial("wallet")
	if err != nil {
		logger.Fatal("dial wallet", zap.Error(err))
	}
	mailConn, err := node.Dial("mail")
	if err != nil {
		logger.Fatal("dial mail", zap.Error(err))
	}
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	shopConn, err := node.Dial("shop")
	if err != nil {
		logger.Fatal("dial shop", zap.Error(err))
	}
	paymentConn, err := node.Dial("payment")
	if err != nil {
		logger.Fatal("dial payment", zap.Error(err))
	}
	configConn, err := node.Dial("config")
	if err != nil {
		logger.Fatal("dial config", zap.Error(err))
	}

	svc := service.New(r,
		accountv1.NewAccountClient(accountConn),
		playerv1.NewPlayerClient(playerConn),
		walletv1.NewWalletClient(walletConn),
		mailv1.NewMailClient(mailConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		logger,
		service.WithShopClient(shopv1.NewShopClient(shopConn)),
		service.WithPaymentClient(paymentv1.NewPaymentClient(paymentConn)),
		service.WithConfigAdminClient(configv1.NewConfigAdminClient(configConn)),
		service.WithAdminConfig(cfg.Admin))

	// 启动时幂等初始化内置角色，并按配置创建首个 super_admin（已存在则跳过）。
	if err := svc.InitRBAC(rt.Ctx); err != nil {
		logger.Fatal("init rbac", zap.Error(err))
	}
	if err := svc.BootstrapAdmin(rt.Ctx, cfg.Admin.BootstrapUsername, cfg.Admin.BootstrapPassword); err != nil {
		logger.Fatal("bootstrap admin", zap.Error(err))
	}

	if err := node.ServeGRPC("admin", func(s *grpc.Server) {
		adminv1.RegisterAdminServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
