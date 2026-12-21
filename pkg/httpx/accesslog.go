package httpx

import (
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"ngame/pkg/tracing"
)

// AccessLog 输出结构化访问日志，并把 trace_id/request_id 一并写入，
// 便于在日志系统里按链路聚合一次请求经过的所有服务。
func AccessLog(logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		logger.Info("http request",
			zap.String("method", c.Request.Method),
			zap.String("path", path),
			zap.Int("status", c.Writer.Status()),
			zap.Duration("cost", time.Since(start)),
			zap.String("client_ip", c.ClientIP()),
			zap.String("request_id", c.GetString(ContextRequestID)),
			zap.String("trace_id", tracing.TraceID(c.Request.Context())),
		)
	}
}
