package httpx

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"ngame/pkg/metrics"
)

// Metrics 采集 HTTP 请求数量与耗时。
//
// path 使用 c.FullPath()（路由模板而非真实路径），避免把用户 ID 等
// 高基数字段带进 Prometheus 标签导致指标爆炸。未匹配路由统一记为 unmatched。
func Metrics(service string) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		metrics.HTTPRequestsTotal.WithLabelValues(
			service,
			c.Request.Method,
			path,
			strconv.Itoa(c.Writer.Status()),
		).Inc()
		metrics.HTTPDuration.WithLabelValues(service, c.Request.Method, path).
			Observe(time.Since(start).Seconds())
	}
}
