// reconcile 是数据一致性对账任务：周期性核对金币账本、支付与邮件发放结果。
//
// 只读运行，发现差异时输出日志并更新 Prometheus 指标，不自动修复数据。
// 支持 -once 单次执行（适合 CronJob/人工排查）或按 interval_seconds 常驻循环。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"

	"ngame/pkg/app"
	"ngame/pkg/config"
	zlog "ngame/pkg/log"
	"ngame/pkg/mysql"
	"ngame/pkg/reconcile"
)

func main() {
	cfgPath := flag.String("config", "configs/local/reconcile.yaml", "config file path")
	once := flag.Bool("once", false, "run one reconcile pass and exit")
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := app.InitObservability(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("init observability", zap.Error(err))
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()

	db, err := mysql.Open(cfg.MySQL)
	if err != nil {
		logger.Fatal("open mysql", zap.Error(err))
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	// Vitess 全局表与玩家分片表不在同一 keyspace 时，用独立连接避免跨 keyspace 查询失败。
	var globalDB = db
	if cfg.Reconcile.GlobalDSN != "" {
		gcfg := cfg.MySQL
		gcfg.DSN = cfg.Reconcile.GlobalDSN
		gcfg.ReadDSN = ""
		globalDB, err = mysql.Open(gcfg)
		if err != nil {
			logger.Fatal("open global mysql", zap.Error(err))
		}
		if sqlDB, err := globalDB.DB(); err == nil {
			defer sqlDB.Close()
		}
	}

	runner := reconcile.New(db, globalDB, logger, cfg.Reconcile.BatchSize, cfg.Reconcile.SampleLimit)
	runOnce := func() {
		results, runErr := runner.Run(ctx)
		for _, res := range results {
			if res.Count > 0 {
				payload, _ := json.Marshal(res.Samples)
				logger.Warn("reconcile mismatches found",
					zap.String("check", res.Check),
					zap.Int64("count", res.Count),
					zap.ByteString("samples", payload))
			} else {
				logger.Info("reconcile check ok", zap.String("check", res.Check))
			}
		}
		if runErr != nil {
			logger.Error("reconcile failed", zap.Error(runErr))
		}
	}

	if *once || cfg.Reconcile.IntervalSeconds <= 0 {
		runOnce()
		return
	}

	interval := time.Duration(cfg.Reconcile.IntervalSeconds) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	logger.Info("reconcile started", zap.Duration("interval", interval))
	runOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}
