// wallet 服务入口：金币强一致账本（余额查询、幂等入账/扣减）。
package main

import (
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/wallet/repo"
	"ngame/internal/wallet/service"
	"ngame/pkg/app"
	"ngame/pkg/maintenance"
)

func main() {
	cfgPath := flag.String("config", "configs/local/wallet.yaml", "config file path")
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

	// node 编号 7 分配给 wallet 服务，避免与其他服务生成相同雪花 ID
	svc := service.New(r, logger)

	// 金币流水保留策略：默认 0 不清理。账本是幂等去重依据，启用前必须先归档并
	// 确认保留时长大于业务幂等窗口，否则历史 biz_id 重放可能重复入账。
	maintenance.Run(ctx, db, []maintenance.Task{
		{
			Name:       "gold_ledger",
			Table:      "gold_ledger",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.LedgerDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
	}, logger)

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	if err := node.ServeGRPC("wallet", func(s *grpc.Server) {
		walletv1.RegisterWalletServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
