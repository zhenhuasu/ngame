package app

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"ngame/pkg/config"
	zlog "ngame/pkg/log"
	"ngame/pkg/metrics"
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
	// Workers 统一托管后台周期任务，退出时先取消并等待收敛再关闭 gRPC/中间件。
	Workers *WorkerGroup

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
	workers := NewWorkerGroup(ctx, defaultWorkerWaitTimeout)
	// /readyz 与 metrics 同端口暴露后台任务健康状况；任务意外退出时返回 503。
	metrics.SetReadiness(workers.Readiness)
	return &Runtime{
		Cfg:             cfg,
		Logger:          logger,
		Ctx:             ctx,
		Cancel:          cancel,
		Workers:         workers,
		shutdownTracing: shutdownTracing,
	}, nil
}

// ShutdownWorkers 取消后台任务并在 ctx 内等待其退出。
//
// 作为 Node.ServeGRPC 的 shutdown 回调传入，保证先结束后台循环再停 RPC，
// 避免后台任务继续使用即将关闭的数据库/消息队列。
func (r *Runtime) ShutdownWorkers(ctx context.Context) error {
	if r == nil || r.Workers == nil {
		return nil
	}
	return r.Workers.Shutdown(ctx)
}

// Close 按逆序释放 Runtime 资源：取消根 context、flush 追踪数据并同步日志。
//
// 追踪 flush 设置超时，避免采集端不可用时进程退出卡死；Cancel 可重复调用。
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	// 防御性兜底：正常路径已在 ServeGRPC 回调里等待 worker 退出；
	// 启动失败或异常退出时仍保证后台任务在刷新日志/追踪前取消并收敛。
	if r.Workers != nil {
		ctx, cancel := context.WithTimeout(context.Background(), defaultWorkerWaitTimeout)
		_ = r.Workers.Shutdown(ctx)
		cancel()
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
