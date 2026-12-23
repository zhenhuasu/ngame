// analytics 服务入口：消费战斗记录/风控事件并批量写入 ClickHouse。
//
// 该服务不在请求主链路上：消费失败原地重试，ClickHouse 写入失败只告警丢弃当前批，
// 不影响 battle/player 等核心服务的结算与发奖。ClickHouse 未启用时仅保持空转/可启动，
// 便于本地不部署分析库。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"

	"ngame/pkg/app"
	"ngame/pkg/broker"
	chstore "ngame/pkg/clickhouse"
	"ngame/pkg/config"
	"ngame/pkg/event"
	zlog "ngame/pkg/log"
)

func main() {
	cfgPath := flag.String("config", "configs/local/analytics.yaml", "config file path")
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

	chClient, err := chstore.Open(cfg.ClickHouse, logger)
	if err != nil {
		logger.Fatal("open clickhouse", zap.Error(err))
	}
	if chClient != nil {
		chClient.Start(ctx)
		logger.Info("clickhouse analytics enabled",
			zap.Strings("addrs", cfg.ClickHouse.Addrs),
			zap.String("database", cfg.ClickHouse.Database))
	} else {
		logger.Info("clickhouse disabled, analytics will acknowledge events without writing")
	}

	mq, err := broker.Open(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("open broker", zap.Error(err))
	}
	defer mq.Close()

	if err := mq.Subscribe(ctx, event.SubjectBattleRecorded, "analytics-battle", func(c context.Context, data []byte) error {
		var evt event.BattleRecorded
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode battle.recorded", zap.Error(err))
			return nil // 非法消息直接确认，避免无限重投阻塞分区
		}
		if chClient == nil {
			return nil
		}
		err := chClient.AddBattleRecord(c, chstore.BattleRecord{
			ID:          evt.ID,
			BattleID:    evt.BattleID,
			PlayerID:    evt.PlayerID,
			StageID:     evt.StageID,
			Seed:        evt.Seed,
			ActionsJSON: evt.ActionsJSON,
			ResultJSON:  evt.ResultJSON,
			Verified:    evt.Verified,
			VerifyMode:  evt.VerifyMode,
			CreatedAt:   time.Unix(evt.CreatedAt, 0),
		})
		// 队列满属于主动丢弃分析数据，必须确认消息，不能让 Kafka 分区无限重试阻塞。
		if errors.Is(err, chstore.ErrQueueFull) {
			return nil
		}
		return err
	}); err != nil {
		logger.Fatal("subscribe battle.recorded", zap.Error(err))
	}

	if err := mq.Subscribe(ctx, event.SubjectRiskEvent, "analytics-risk", func(c context.Context, data []byte) error {
		var evt event.RiskEvent
		if err := json.Unmarshal(data, &evt); err != nil {
			logger.Error("decode risk.event", zap.Error(err))
			return nil
		}
		if chClient == nil {
			return nil
		}
		err := chClient.AddRiskEvent(c, chstore.RiskEvent{
			ID:        evt.ID,
			EventType: evt.EventType,
			PlayerID:  evt.PlayerID,
			BattleID:  evt.BattleID,
			Severity:  evt.Severity,
			Detail:    evt.Detail,
			CreatedAt: time.Unix(evt.CreatedAt, 0),
		})
		if errors.Is(err, chstore.ErrQueueFull) {
			return nil
		}
		return err
	}); err != nil {
		logger.Fatal("subscribe risk.event", zap.Error(err))
	}

	logger.Info("analytics started")
	app.WaitForSignal()
	// 先停止消息消费（等待在途 handler 把数据放入队列），再取消 root ctx 触发 ClickHouse flush。
	mq.Close()
	cancel()
	chClient.Wait()
	chClient.Close()
	logger.Info("analytics stopped")
}
