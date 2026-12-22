package httpx

import (
	"hash/fnv"
	"math"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"ngame/pkg/tracing"
)

// AccessLog 输出全量结构化访问日志（本地开发/排障用）。
func AccessLog(logger *zap.Logger) gin.HandlerFunc {
	return AccessLogSampled(logger, 1, 0)
}

// AccessLogSampled 按采样率记录成功请求，错误与慢请求始终记录。
//
// 50 万 QPS 场景下全量访问日志成本不可接受：
//   - 非 2xx/3xx 响应（错误）始终记录；
//   - 耗时超过 slowThreshold 的请求始终记录；
//   - 其余请求按 sampleRate 使用 request_id 哈希确定性采样，
//     同一请求在日志聚合中不会因随机采样产生偏差。
func AccessLogSampled(logger *zap.Logger, sampleRate float64, slowThreshold time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		cost := time.Since(start)
		status := c.Writer.Status()
		slow := slowThreshold > 0 && cost >= slowThreshold
		// 2xx/3xx 且非慢请求才进入采样判断；错误和慢请求必须保留
		if status < 400 && !slow && !shouldSample(c.GetString(ContextRequestID), sampleRate) {
			return
		}

		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		logger.Info("http request",
			zap.String("method", c.Request.Method),
			zap.String("path", path),
			zap.Int("status", status),
			zap.Duration("cost", cost),
			zap.String("client_ip", c.ClientIP()),
			zap.String("request_id", c.GetString(ContextRequestID)),
			zap.String("trace_id", tracing.TraceID(c.Request.Context())),
		)
	}
}

// shouldSample 根据 request_id 哈希判断是否采样。
// sampleRate>=1 时全量记录；<=0 时仅由调用方保留错误/慢请求。
func shouldSample(seed string, sampleRate float64) bool {
	if sampleRate >= 1 {
		return true
	}
	if sampleRate <= 0 {
		return false
	}
	if seed == "" {
		return false
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	// 把 32 位哈希映射到 [0,1)
	ratio := float64(h.Sum32()) / float64(math.MaxUint32)
	return ratio < sampleRate
}
