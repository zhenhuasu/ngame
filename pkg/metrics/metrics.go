// Package metrics 统一定义并暴露 Prometheus 指标。
//
// 所有服务共用同一组指标定义，通过标签区分服务/接口/结果；
// 指标在包初始化时注册到默认 Registry，服务只需启动 metrics HTTP 端点。
//
// 指标按领域拆分在同包的 metrics_*.go 文件中：本文件只保留抓取端点与生命周期，
// metrics_base.go 保留 HTTP/gRPC/MQ/outbox 等基础指标，业务域指标各自独立维护，
// 新增领域无需修改单一巨型文件，同时指标名、标签与导出变量名保持不变。
package metrics

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

// readinessMu 保护 readinessFn。就绪检查由 app 包注册，metrics 包不反向依赖 app，
// 让所有服务都能在既有 metrics 端口上暴露统一的 /readyz 端点。
var (
	readinessMu sync.RWMutex
	readinessFn func() error
)

// SetReadiness 注册进程就绪检查函数；fn 返回错误时 /readyz 返回 503。
//
// 传入 nil 清除检查，恢复到默认就绪行为，便于单测隔离。
func SetReadiness(fn func() error) {
	readinessMu.Lock()
	readinessFn = fn
	readinessMu.Unlock()
}

// readinessHandler 响应 /readyz：200 表示就绪，503 表示后台任务异常退出等未就绪状态。
func readinessHandler(w http.ResponseWriter, _ *http.Request) {
	readinessMu.RLock()
	fn := readinessFn
	readinessMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	if fn != nil {
		if err := fn(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status": "not_ready",
				"reason": err.Error(),
			})
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

// Handler 返回 Prometheus 抓取处理器。
func Handler() http.Handler {
	return promhttp.Handler()
}

// Serve 在 addr 上启动 metrics HTTP 服务（含 /metrics 与 /readyz），并在 ctx 结束时优雅关闭。
// addr 为空时不做任何事。
func Serve(ctx context.Context, addr string, logger *zap.Logger) {
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", Handler())
	mux.HandleFunc("/readyz", readinessHandler)
	// metrics 端点也给短超时，避免异常连接长期占用抓取端口。
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() {
		logger.Info("metrics server started", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server", zap.Error(err))
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
}
