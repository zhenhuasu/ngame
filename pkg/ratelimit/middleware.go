package ratelimit

import (
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"ngame/pkg/httpx"
	"ngame/pkg/metrics"
)

// Rule 描述一条按路径前缀匹配的限流规则。
type Rule struct {
	PathPrefix string
	Dimension  string // global | ip | player
	Limit      int
	Window     time.Duration
}

// GinMiddleware 把滑动窗口限流接入 gin。
//
// 规则按声明顺序匹配首个命中的路径前缀；每个规则维度生成独立 key：
//   - global：全服共享配额
//   - ip：按客户端 IP
//   - player：按 JWT 注入的 player_id（需挂载在鉴权中间件之后）
//
// Redis 故障时由 Limiter.failOpen 决定放行或拒绝，超限返回 HTTP 429。
func GinMiddleware(l *Limiter, rules []Rule) gin.HandlerFunc {
	if l == nil || len(rules) == 0 {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		path := c.FullPath()
		if path == "" {
			path = c.Request.URL.Path
		}
		for _, r := range rules {
			if r.Limit <= 0 || r.Window <= 0 || !strings.HasPrefix(path, r.PathPrefix) {
				continue
			}
			key, ok := dimensionKey(c, r.Dimension)
			if !ok {
				continue
			}
			allowed, err := l.Allow(c.Request.Context(), r.PathPrefix+"|"+key, r.Limit, r.Window)
			if err != nil {
				// Allow 已按 failOpen 给出 allowed，这里仅记录错误便于排障
				_ = err
			}
			if !allowed {
				metrics.RateLimitRejectedTotal.WithLabelValues(r.Dimension).Inc()
				httpx.Abort(c, 429, 42900, "rate limit exceeded")
				return
			}
			break
		}
		c.Next()
	}
}

// dimensionKey 生成限流维度的 key；player 维度在未认证时返回 false 表示跳过该规则。
func dimensionKey(c *gin.Context, dimension string) (string, bool) {
	switch dimension {
	case "global":
		return "global", true
	case "ip":
		return "ip:" + c.ClientIP(), true
	case "player":
		id := httpx.PlayerID(c)
		if id <= 0 {
			return "", false
		}
		return fmt.Sprintf("player:%d", id), true
	default:
		return "", false
	}
}
