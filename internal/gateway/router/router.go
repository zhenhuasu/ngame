// Package router 组装网关的 gin 路由与中间件。
package router

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"ngame/internal/gateway/handler"
	"ngame/internal/gateway/session"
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
// 限流按配置 mode/strategy 拆分：普通接口默认走进程内令牌桶（零 Redis 开销），
// 登录/支付等敏感接口使用 Redis 滑动窗口做全集群配额。
func New(h *handler.Handlers, cfg *config.Config, logger *zap.Logger, limiter *ratelimit.Limiter, sessionValidator *session.Validator) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()

	// 访问日志按采样率记录，错误/慢请求始终保留，避免 50 万 QPS 打爆磁盘
	sampleRate := cfg.Log.AccessSampleRate
	if sampleRate <= 0 {
		if cfg.Log.Development {
			sampleRate = 1
		} else {
			sampleRate = 0.01
		}
	}
	slowThreshold := time.Duration(cfg.Log.SlowThresholdMs) * time.Millisecond
	if slowThreshold <= 0 {
		slowThreshold = 500 * time.Millisecond
	}

	r.Use(
		httpx.RequestID(),
		httpx.Metrics("gateway"),
		httpx.AccessLogSampled(logger, sampleRate, slowThreshold),
		httpx.Recovery(),
	)

	rlMode := strings.ToLower(strings.TrimSpace(cfg.RateLimit.Mode))
	if rlMode == "" {
		rlMode = "hybrid"
	}
	// 进程级令牌桶作为第一道防突发保护；mode=redis 时完全交给 Redis 配额
	if cfg.RateLimit.Enabled && rlMode != "redis" {
		rps := cfg.RateLimit.LocalRPS
		if rps <= 0 {
			rps = 200
		}
		burst := cfg.RateLimit.LocalBurst
		if burst <= 0 {
			burst = 400
		}
		r.Use(httpx.RateLimit(rps, burst))
	}

	var publicLocal, publicRedis, playerLocal, playerRedis []ratelimit.Rule
	if cfg.RateLimit.Enabled {
		for _, rule := range cfg.RateLimit.Rules {
			strategy := strings.ToLower(strings.TrimSpace(rule.Strategy))
			if strategy == "" {
				strategy = "redis"
			}
			// mode 为 local/redis 时强制覆盖单条规则策略，方便整体降级或切换
			if rlMode == "local" {
				strategy = "local"
			} else if rlMode == "redis" {
				strategy = "redis"
			}
			rr := ratelimit.Rule{
				PathPrefix: rule.PathPrefix,
				Dimension:  rule.Dimension,
				Limit:      rule.Limit,
				Window:     time.Duration(rule.WindowSeconds) * time.Second,
			}
			if rule.Dimension == "player" {
				if strategy == "local" {
					playerLocal = append(playerLocal, rr)
				} else {
					playerRedis = append(playerRedis, rr)
				}
			} else {
				if strategy == "local" {
					publicLocal = append(publicLocal, rr)
				} else {
					publicRedis = append(publicRedis, rr)
				}
			}
		}
	}
	// Redis 不可用且 fail_open 降级时，把原 Redis 规则并入本地限流，至少保留近似保护
	if limiter == nil {
		publicLocal = append(publicLocal, publicRedis...)
		playerLocal = append(playerLocal, playerRedis...)
		publicRedis, playerRedis = nil, nil
	}

	localLimiter := ratelimit.NewLocalLimiter(0)
	if len(publicLocal) > 0 {
		r.Use(ratelimit.LocalGinMiddleware(localLimiter, publicLocal))
	}
	if limiter != nil && len(publicRedis) > 0 {
		r.Use(ratelimit.GinMiddleware(limiter, publicRedis))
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

	// 公开接口：公告查询
	api.GET("/announcements", h.ListAnnouncements)

	// 公开接口：支付渠道回调，依赖渠道签名而非 JWT
	api.POST("/payment/notify", h.PaymentNotify)

	// 管理接口：独立的静态 Token 鉴权；未配置 token 时不注册路由
	if cfg.Risk.AdminToken != "" {
		admin := api.Group("/admin")
		admin.Use(adminToken(cfg.Risk.AdminToken))
		admin.GET("/risk-events", h.ListRiskEvents)
		admin.GET("/presence/online", h.GetPresenceStats)
		// 阶段二批次 3：全服邮件与公告创建（写操作记录审计日志）
		admin.POST("/global-mails", h.CreateGlobalMail)
		admin.POST("/announcements", h.CreateAnnouncement)
		// 阶段二批次 4：赛季配置创建、状态启停与手动结算（写操作记录审计日志）
		admin.POST("/rank/seasons", h.CreateRankSeason)
		admin.POST("/rank/seasons/:season_id/status", h.UpdateRankSeasonStatus)
		admin.POST("/rank/seasons/:season_id/settle", h.SettleRankSeason)
		// 阶段三批次 A：GM 后台玩家总览、发奖/发邮件、账号控制与审计查询
		admin.GET("/players/:player_id", h.GetAdminPlayerOverview)
		admin.POST("/players/:player_id/rewards", h.GrantAdminReward)
		admin.POST("/players/:player_id/mails", h.SendAdminMail)
		admin.POST("/players/:player_id/ban", h.BanAdminPlayer)
		admin.POST("/players/:player_id/unban", h.UnbanAdminPlayer)
		admin.POST("/players/:player_id/kick", h.KickAdminPlayer)
		admin.POST("/players/:player_id/mute", h.MuteAdminPlayer)
		admin.GET("/audit-logs", h.ListAdminAuditLogs)
	}

	// 需要登录的接口：启用会话版本校验时在 JWT 解析后比对账号当前版本/封禁状态
	sec := api.Group("")
	if sessionValidator != nil {
		sec.Use(httpx.JWTAuthWithValidator(cfg.JWT.Secret, sessionValidator.Validate))
	} else {
		sec.Use(httpx.JWTAuth(cfg.JWT.Secret))
	}
	if len(playerLocal) > 0 {
		sec.Use(ratelimit.LocalGinMiddleware(localLimiter, playerLocal))
	}
	if limiter != nil && len(playerRedis) > 0 {
		sec.Use(ratelimit.GinMiddleware(limiter, playerRedis))
	}
	sec.POST("/auth/logout", h.Logout)
	sec.POST("/auth/bind", h.BindAccount)
	sec.GET("/player/profile", h.GetProfile)
	sec.PATCH("/player/profile", h.UpdateProfile)
	sec.GET("/wallet/balance", h.GetWalletBalance)
	sec.GET("/config/stage/:id", h.GetStage)
	sec.GET("/stages", h.ListStages)
	sec.GET("/player/progress", h.GetProgress)
	sec.POST("/stages/:id/rewards/claim", h.ClaimStageReward)
	sec.POST("/battle/start", h.StartBattle)
	sec.POST("/battle/settle", h.SettleBattle)
	sec.GET("/battle/:id", h.GetBattle)
	sec.GET("/rank/:stage_id", h.GetTop)
	// 阶段二批次 4：赛季多维榜、历史快照分页；静态段优先于 :stage_id 匹配。
	sec.GET("/rank/seasons", h.ListRankSeasons)
	sec.GET("/rank/seasons/:season_id", h.GetSeasonRank)
	sec.GET("/rank/seasons/:season_id/snapshots", h.ListSeasonSnapshots)
	sec.POST("/presence/heartbeat", h.Heartbeat)
	sec.GET("/presence/online", h.GetOnline)
	sec.GET("/inventory", h.GetInventory)
	sec.GET("/towers", h.GetTowers)
	sec.POST("/towers/:id/upgrade", h.UpgradeTower)
	sec.POST("/inventory/use", h.UseItem)
	sec.GET("/shop/products", h.ListShopProducts)
	sec.POST("/shop/buy", h.BuyShopProduct)
	sec.GET("/shop/orders/:id", h.GetShopOrder)
	sec.GET("/mails", h.ListMails)
	sec.POST("/mails/:id/read", h.ReadMail)
	sec.POST("/mails/:id/claim", h.ClaimMail)
	sec.POST("/payment/order", h.CreateOrder)
	sec.GET("/payment/order/:id", h.GetOrder)
	sec.POST("/payment/mock/pay", h.MockPay)
	// 阶段二留存：签到、任务、成就与新手引导
	sec.GET("/signin", h.GetSignin)
	sec.POST("/signin", h.Signin)
	sec.GET("/quests", h.GetQuests)
	sec.POST("/quests/:id/claim", h.ClaimQuest)
	sec.GET("/achievements", h.GetAchievements)
	sec.POST("/achievements/:id/claim", h.ClaimAchievement)
	sec.GET("/player/guide", h.GetGuide)
	sec.POST("/player/guide", h.AdvanceGuide)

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
