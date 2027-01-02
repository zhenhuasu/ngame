// config 服务入口：加载关卡配置并提供 gRPC 下发。
package main

import (
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/repo"
	"ngame/internal/config/service"
	"ngame/pkg/app"
)

func main() {
	cfgPath := flag.String("config", "configs/local/config.yaml", "config file path")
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
	if err := r.SeedDefault(ctx); err != nil {
		logger.Fatal("seed default stage", zap.Error(err))
	}

	svc := service.New(r, logger)
	// 存量配置回填 v1 快照，保证上线后历史版本可查询、可回滚；幂等执行不覆盖已有版本。
	if err := svc.EnsureVersionBaseline(ctx); err != nil {
		logger.Fatal("ensure config version baseline", zap.Error(err))
	}
	if err := svc.Load(ctx); err != nil {
		logger.Fatal("load config", zap.Error(err))
	}
	// 多副本热刷新：轮询 config_release 最大 ID，发现其他副本发布/回滚后重载内存缓存。
	reloadInterval := time.Duration(cfg.ConfigService.ReloadIntervalSeconds) * time.Second
	if reloadInterval <= 0 {
		reloadInterval = 2 * time.Second
	}
	rt.Workers.Every("config-reloader", reloadInterval, false, svc.ReloadOnce)

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	if err := node.ServeGRPC("config", func(s *grpc.Server) {
		configv1.RegisterConfigServer(s, svc)
		// ConfigAdmin 与 ConfigServer 共用同一实例，发布/回滚后可立即刷新本实例缓存。
		configv1.RegisterConfigAdminServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
