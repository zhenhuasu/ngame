// battle 服务入口：开局下发 seed、结算重放校验、发布结算事件。
package main

import (
	"context"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/battle/repo"
	"ngame/internal/battle/service"
	"ngame/internal/battle/state"
	"ngame/pkg/app"
	"ngame/pkg/broker"
	"ngame/pkg/idgen"
	"ngame/pkg/maintenance"
	"ngame/pkg/outbox"
	"ngame/pkg/redis"
)

func main() {
	cfgPath := flag.String("config", "configs/local/battle.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

	// 本地消息表：战斗结算状态确认后先落 outbox，再由 relay 至少一次投递，
	// 避免结算成功但奖励事件丢失；消费端按 battle_id 幂等。
	var outboxStore *outbox.Store
	db, err := app.OpenMySQL(cfg.MySQL, func(db *gorm.DB) error {
		if err := repo.New(db).AutoMigrate(); err != nil {
			return err
		}
		outboxStore = outbox.NewStoreWithTable(db, cfg.MySQL.OutboxTable)
		return outboxStore.AutoMigrate()
	})
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	if outboxStore == nil {
		outboxStore = outbox.NewStoreWithTable(db, cfg.MySQL.OutboxTable)
	}
	// relay 运行参数：默认两阶段；lease 覆盖单批发布耗时，concurrency>1 时按 partition_key 分片保序。
	outboxStore.SetRelayOptions(outbox.RelayOptions{
		Owner:       outbox.DefaultOwner(),
		Lease:       time.Duration(cfg.Outbox.LeaseSeconds) * time.Second,
		Concurrency: cfg.Outbox.Concurrency,
		Legacy:      !cfg.Outbox.TwoPhaseEnabled(),
	})
	r := repo.New(db)

	rdb, err := redis.Open(cfg.Redis)
	if err != nil {
		logger.Fatal("open redis", zap.Error(err))
	}

	node, err := app.OpenNode(cfg, logger)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer node.Close()
	// 注册 etcd resolver，用于通过服务名发现 config 服务
	cfgConn, err := node.Dial("config")
	if err != nil {
		logger.Fatal("dial config", zap.Error(err))
	}
	configCli := configv1.NewConfigClient(cfgConn)
	playerConn, err := node.Dial("player")
	if err != nil {
		logger.Fatal("dial player", zap.Error(err))
	}
	inventoryConn, err := node.Dial("inventory")
	if err != nil {
		logger.Fatal("dial inventory", zap.Error(err))
	}
	// social 为可选依赖：未部署或不可用时 Start 按无助战加成降级，不阻断战斗主流程。
	socialConn, socialErr := node.Dial("social")
	if socialErr != nil {
		logger.Warn("dial social failed, assist disabled", zap.Error(socialErr))
	}

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	svc := service.New(state.NewStore(rdb), r, configCli,
		playerv1.NewPlayerClient(playerConn),
		inventoryv1.NewInventoryClient(inventoryConn),
		mq, outboxStore,
		idgen.NewSnowflake(idgen.NodeFromHost(3)), cfg.Battle, logger)
	if socialErr == nil {
		svc.SetSocialClient(socialv1.NewSocialClient(socialConn))
	}

	// 后台 relay：轮询 outbox 并投递到配置的 broker（本地 NATS / 生产 Kafka），
	// 两阶段模式下多副本通过 SKIP LOCKED + 租约抢占，发布在事务外执行。
	outbox.Run(ctx, outboxStore, func(c context.Context, subject, key string, payload []byte) error {
		return mq.Publish(c, subject, key, payload)
	}, time.Duration(cfg.Outbox.PollIntervalMs)*time.Millisecond, cfg.Outbox.BatchSize, logger)

	// 大表分批清理：已发布 outbox、过期战斗记录与风控事件（0 表示禁用对应任务）
	maintenance.Run(ctx, db, []maintenance.Task{
		{
			Name:       "outbox_published",
			Table:      "outbox_event",
			TimeColumn: "published_at",
			ExtraWhere: "status = 'published' AND published_at IS NOT NULL",
			OlderThan:  time.Duration(cfg.Retention.OutboxPublishedHours) * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
		{
			Name:       "battle_record",
			Table:      "battle_record",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.BattleRecordDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
		{
			Name:       "risk_event",
			Table:      "risk_event",
			TimeColumn: "created_at",
			OlderThan:  time.Duration(cfg.Retention.RiskEventDays) * 24 * time.Hour,
			BatchSize:  1000,
			Pause:      100 * time.Millisecond,
		},
	}, logger)

	if err := node.ServeGRPC("battle", func(s *grpc.Server) {
		battlev1.RegisterBattleServer(s, svc)
	}, rt.ShutdownWorkers); err != nil {
		logger.Fatal("serve grpc", zap.Error(err))
	}
}
