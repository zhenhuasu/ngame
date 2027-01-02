// account 服务入口：游客/账号登录注册，签发 JWT。
package main

import (
	"flag"
	"log"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/internal/account/repo"
	"ngame/internal/account/service"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/idgen"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/account.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger := rt.Cfg, rt.Logger

	db, err := app.OpenMySQL(cfg.MySQL, func(db *gorm.DB) error {
		return repo.New(db).AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	r := repo.New(db)

	// 登录成功事件用于任务/活动进度，失败只降级不影响登录。
	mq, err := broker.Open(rt.Ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	// Redis 用于登出时主动删除网关会话版本缓存，使旧 token 尽快在全集群失效。
	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}
	defer rdb.Close()

	// node 编号 1 分配给 account 服务，其他服务使用各自编号避免 ID 冲突
	svc := service.New(r, idgen.NewSnowflake(idgen.NodeFromHost(1)), cfg.JWT, cfg.Region, mq, rdb, logger,
		service.WithSecurityConfig(cfg.AccountSecurity))

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()

	if err := node.ServeGRPC("account", func(s *grpc.Server) {
		accountv1.RegisterAccountServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
