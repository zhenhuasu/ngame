// config 服务入口：加载关卡配置并提供 gRPC 下发。
package main

import (
	"flag"
	"log"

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
	if err := svc.Load(ctx); err != nil {
		logger.Fatal("load config", zap.Error(err))
	}

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	if err := node.ServeGRPC("config", func(s *grpc.Server) {
		configv1.RegisterConfigServer(s, svc)
	}, rt.Cancel); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
