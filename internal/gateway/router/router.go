// Package router 组装网关的 gin 路由与中间件。
package router

import (
	"crypto/subtle"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"ngame/internal/gateway/handler"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
	"ngame/pkg/ratelimit"
)

// New 构建 gin 引擎。
//
// 路由分层：
//   - /healthz、/api/v1/auth/*、/api/v1/payment/notify 为公开接口；
//   - /api/v1/admin/* 使用独立的 X-Admin-Token 管理密钥；
//   - 其余业务接口统一经过 JWT 鉴权。
//
// 中间件顺序：请求 ID → 指标 → 访问日志（含 trace_id）→ panic 恢复 → 本地令牌桶防突发
// → Redis 分布式滑动窗口限流（global/ip 规则）→ 路由 → JWT 后再叠加 player 维度限流。
func New(h *handler.Handlers, cfg *config.Config, logger *zap.Logger, limiter *ratelimit.Limiter) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(
		httpx.RequestID(),
		httpx.Metrics("gateway"),
		httpx.AccessLog(logger),
		httpx.Recovery(),
		// 进程内令牌桶作为第一道防突发保护，Redis 滑动窗口作为全局配额
		httpx.RateLimit(200, 400),
	)

	var publicRules, playerRules []ratelimit.Rule
	if cfg.RateLimit.Enabled {
		for _, rule := range cfg.RateLimit.Rules {
			rr := ratelimit.Rule{
				PathPrefix: rule.PathPrefix,
				Dimension:  rule.Dimension,
				Limit:      rule.Limit,
				Window:     time.Duration(rule.WindowSeconds) * time.Second,
			}
			if rule.Dimension == "player" {
				playerRules = append(playerRules, rr)
			} else {
				publicRules = append(publicRules, rr)
			}
		}
	}
	if limiter != nil && len(publicRules) > 0 {
		r.Use(ratelimit.GinMiddleware(limiter, publicRules))
	}

	r.GET("/healthz", func(c *gin.Context) {
		httpx.OK(c, gin.H{"status": "ok"})
	})

	api := r.Group("/api/v1")

	// 公开接口：登录注册
	auth := api.Group("/auth")
	auth.POST("/guest", h.GuestLogin)
	auth.POST("/register", h.Register)
	auth.POST("/login", h.Login)

	// 公开接口：支付渠道回调，依赖渠道签名而非 JWT
	api.POST("/payment/notify", h.PaymentNotify)

	// 管理接口：独立的静态 Token 鉴权；未配置 token 时不注册路由
	if cfg.Risk.AdminToken != "" {
		admin := api.Group("/admin")
		admin.Use(adminToken(cfg.Risk.AdminToken))
		admin.GET("/risk-events", h.ListRiskEvents)
	}

	// 需要登录的接口
	sec := api.Group("")
	sec.Use(httpx.JWTAuth(cfg.JWT.Secret))
	if limiter != nil && len(playerRules) > 0 {
		sec.Use(ratelimit.GinMiddleware(limiter, playerRules))
	}
	sec.GET("/player/profile", h.GetProfile)
	sec.GET("/config/stage/:id", h.GetStage)
	sec.POST("/battle/start", h.StartBattle)
	sec.POST("/battle/settle", h.SettleBattle)
	sec.GET("/battle/:id", h.GetBattle)
	sec.GET("/rank/:stage_id", h.GetTop)
	sec.GET("/inventory", h.GetInventory)
	sec.GET("/towers", h.GetTowers)
	sec.GET("/mails", h.ListMails)
	sec.POST("/mails/:id/read", h.ReadMail)
	sec.POST("/mails/:id/claim", h.ClaimMail)
	sec.POST("/payment/order", h.CreateOrder)
	sec.GET("/payment/order/:id", h.GetOrder)
	sec.POST("/payment/mock/pay", h.MockPay)

	return r
}

// adminToken 校验管理端静态密钥，使用恒定时间比较避免时序侧信道。
func adminToken(expected string) gin.HandlerFunc {
	return func(c *gin.Context) {
		got := c.GetHeader("X-Admin-Token")
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			httpx.Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "admin token required")
			return
		}
		c.Next()
	}
}
