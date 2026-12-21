package app

import (
	"context"

	"go.uber.org/zap"

	"ngame/pkg/config"
	"ngame/pkg/metrics"
	"ngame/pkg/tracing"
)

// InitObservability 启动链路追踪导出器与 Prometheus 指标端点。
//
// 所有服务入口共用这一处初始化，返回的 shutdown 用于进程退出前 flush 追踪数据。
// 配置未启用时各组件自身为空实现，调用方无需分支判断。
func InitObservability(ctx context.Context, cfg *config.Config, logger *zap.Logger) (func(context.Context) error, error) {
	shutdown, err := tracing.Init(ctx, cfg.Service, cfg.Tracing)
	if err != nil {
		return nil, err
	}
	metrics.Serve(ctx, cfg.Metrics.Addr, logger)
	return shutdown, nil
}
