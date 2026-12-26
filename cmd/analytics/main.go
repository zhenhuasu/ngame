// analytics 服务入口：消费战斗记录/风控事件并批量写入 ClickHouse。
//
// 该服务不在请求主链路上：消费失败原地重试，ClickHouse 写入失败只告警丢弃当前批，
// 不影响 battle/player 等核心服务的结算与发奖。ClickHouse 未启用时仅保持空转/可启动，
// 便于本地不部署分析库。
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"time"

	"go.uber.org/zap"

	"ngame/pkg/app"
	"ngame/pkg/broker"
	chstore "ngame/pkg/clickhouse"
	"ngame/pkg/event"
)

func main() {
	cfgPath := flag.String("config", "configs/local/analytics.yaml", "config file path")
	flag.Parse()

	rt, err := app.Boot(*cfgPath)
	if err != nil {
		log.Fatalf("bootstrap: %v", err)
	}
	defer rt.Close()
	cfg, logger, ctx := rt.Cfg, rt.Logger, rt.Ctx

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

	if err := broker.SubscribeJSON(ctx, mq, event.SubjectBattleRecorded, "analytics-battle", logger,
		func(c context.Context, evt event.BattleRecorded) error {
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

	if err := broker.SubscribeJSON(ctx, mq, event.SubjectRiskEvent, "analytics-risk", logger,
		func(c context.Context, evt event.RiskEvent) error {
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
	rt.Cancel()
	chClient.Wait()
	chClient.Close()
	logger.Info("analytics stopped")
}
