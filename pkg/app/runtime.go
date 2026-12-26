package app

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"ngame/pkg/config"
	zlog "ngame/pkg/log"
)

// Runtime 聚合服务启动阶段的公共运行时资源。
//
// 各服务入口都需要加载配置、初始化日志/链路/指标并创建可取消的根 context；
// 统一放在这里可以让 main 只保留依赖装配和业务后台任务，退出顺序也由 Close 保证。
type Runtime struct {
	Cfg    *config.Config
	Logger *zap.Logger
	// Ctx 在进程收到退出信号或 Close 被调用时取消，用于通知后台任务停止。
	Ctx    context.Context
	Cancel context.CancelFunc

	shutdownTracing func(context.Context) error
}

// Boot 加载配置并初始化日志、链路追踪与指标端点。
//
// 返回 error 而非直接 Fatal，让调用方决定如何记录启动失败；失败时会回收已初始化资源。
func Boot(cfgPath string) (*Runtime, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	logger, err := zlog.New(cfg.Log)
	if err != nil {
		return nil, fmt.Errorf("init log: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	shutdownTracing, err := InitObservability(ctx, cfg, logger)
	if err != nil {
		cancel()
		_ = logger.Sync()
		return nil, fmt.Errorf("init observability: %w", err)
	}
	return &Runtime{
		Cfg:             cfg,
		Logger:          logger,
		Ctx:             ctx,
		Cancel:          cancel,
		shutdownTracing: shutdownTracing,
	}, nil
}

// Close 按逆序释放 Runtime 资源：取消根 context、flush 追踪数据并同步日志。
//
// 追踪 flush 设置超时，避免采集端不可用时进程退出卡死；Cancel 可重复调用。
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	if r.Cancel != nil {
		r.Cancel()
	}
	if r.shutdownTracing != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.shutdownTracing(ctx)
	}
	if r.Logger != nil {
		_ = r.Logger.Sync()
	}
}
