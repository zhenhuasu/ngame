// Package router 组装网关的 gin 路由与中间件。
package router

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/gateway/governance"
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

	var publicLocal, publicRedis, playerLocal, playerRedis, adminLocal, adminRedis []ratelimit.Rule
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
			switch rule.Dimension {
			case "player":
				if strategy == "local" {
					playerLocal = append(playerLocal, rr)
				} else {
					playerRedis = append(playerRedis, rr)
				}
			case "admin":
				// admin 维度规则需要认证后的安全 key，单独挂载到管理端路由组，
				// 不能在全局中间件阶段匹配（此时尚未注入管理员身份）。
				if strategy == "local" {
					adminLocal = append(adminLocal, rr)
				} else {
					adminRedis = append(adminRedis, rr)
				}
			default:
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
		adminLocal = append(adminLocal, adminRedis...)
		publicRedis, playerRedis, adminRedis = nil, nil, nil
	}

	localLimiter := ratelimit.NewLocalLimiter(0)
	if len(publicLocal) > 0 {
		r.Use(ratelimit.LocalGinMiddleware(localLimiter, publicLocal))
	}
	if limiter != nil && len(publicRedis) > 0 {
		r.Use(ratelimit.GinMiddleware(limiter, publicRedis))
	}

	// 客户端版本治理：在路由前统一校验 X-Client-Version；治理组件同时供功能开关接口复用。
	gov := governance.New(h.Config, h.Redis, cfg.VersionGovernance, logger)
	if h.Governance == nil {
		h.Governance = gov
	}
	r.Use(gov.Middleware())

	// requireFlag 校验社交等功能开关（按 Region/白名单/百分比灰度，默认关闭）。
	requireFlag := func(flag string) gin.HandlerFunc {
		return func(c *gin.Context) {
			if gov.FeatureEnabled(c.Request.Context(), flag, httpx.Region(c), httpx.PlayerID(c)) {
				c.Next()
				return
			}
			httpx.Abort(c, http.StatusForbidden, errcode.Forbidden, "feature disabled: "+flag)
		}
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

	// 公开接口：公告查询与客户端版本强更配置
	api.GET("/announcements", h.ListAnnouncements)
	api.GET("/config/client-version", h.GetClientVersion)

	// 公开接口：支付渠道回调，依赖渠道签名而非 JWT
	api.POST("/payment/notify", h.PaymentNotify)

	// 管理接口：优先校验 break-glass 静态 X-Admin-Token，否则校验管理员会话 token。
	// 只要配置了静态 token 或存在 admin 下游客户端就注册路由，保证阶段三批次 B 的登录/会话能力可用。
	if cfg.Risk.AdminToken != "" || h.Admin != nil {
		// 登录接口必须公开：不能在认证中间件之后，否则无法签发首个会话 token。
		if h.Admin != nil {
			api.POST("/admin/login", h.AdminLogin)
		}
		admin := api.Group("/admin")
		admin.Use(adminAuth(cfg.Risk.AdminToken, h.Admin))
		if len(adminLocal) > 0 {
			admin.Use(ratelimit.LocalGinMiddleware(localLimiter, adminLocal))
		}
		if limiter != nil && len(adminRedis) > 0 {
			admin.Use(ratelimit.GinMiddleware(limiter, adminRedis))
		}
		// 当前管理员会话：登出与资料查询只需已认证，不额外要求权限点。
		admin.POST("/logout", h.AdminLogout)
		admin.GET("/me", h.GetAdminMe)
		// 风险/在线运维查询与赛季运维
		admin.GET("/risk-events", requirePerm("ops:read"), h.ListRiskEvents)
		admin.GET("/presence/online", requirePerm("ops:read"), h.GetPresenceStats)
		// 阶段二批次 3：全服邮件与公告创建（写操作记录审计日志）
		admin.POST("/global-mails", requirePerm("player:mail"), h.CreateGlobalMail)
		admin.POST("/announcements", requirePerm("player:mail"), h.CreateAnnouncement)
		// 阶段二批次 4：赛季配置创建、状态启停与手动结算（写操作记录审计日志）
		admin.POST("/rank/seasons", requirePerm("ops:write"), h.CreateRankSeason)
		admin.POST("/rank/seasons/:season_id/status", requirePerm("ops:write"), h.UpdateRankSeasonStatus)
		admin.POST("/rank/seasons/:season_id/settle", requirePerm("ops:write"), h.SettleRankSeason)
		// 阶段三批次 A：GM 后台玩家总览、发奖/发邮件、账号控制与审计查询
		admin.GET("/players/:player_id", requirePerm("player:read"), h.GetAdminPlayerOverview)
		admin.POST("/players/:player_id/rewards", requirePerm("player:reward"), h.GrantAdminReward)
		admin.POST("/players/:player_id/mails", requirePerm("player:mail"), h.SendAdminMail)
		admin.POST("/players/:player_id/ban", requirePerm("player:account"), h.BanAdminPlayer)
		admin.POST("/players/:player_id/unban", requirePerm("player:account"), h.UnbanAdminPlayer)
		admin.POST("/players/:player_id/kick", requirePerm("player:account"), h.KickAdminPlayer)
		admin.POST("/players/:player_id/mute", requirePerm("player:account"), h.MuteAdminPlayer)
		admin.POST("/players/:player_id/unlock-login", requirePerm("player:account"), h.UnlockAdminPlayer)
		admin.GET("/audit-logs", requirePerm("audit:read"), h.ListAdminAuditLogs)
		admin.GET("/audit-logs/export", requirePerm("audit:export"), h.ExportAdminAuditLogs)
		// 阶段三批次 B：RBAC 管理员与角色管理
		admin.GET("/admins", requirePerm("rbac:manage"), h.ListAdminAdmins)
		admin.POST("/admins", requirePerm("rbac:manage"), h.CreateAdmin)
		admin.POST("/admins/:admin_id/status", requirePerm("rbac:manage"), h.SetAdminStatus)
		admin.POST("/admins/:admin_id/roles", requirePerm("rbac:manage"), h.SetAdminRoles)
		admin.POST("/admins/:admin_id/reset-password", requirePerm("rbac:manage"), h.ResetAdminPassword)
		admin.GET("/roles", requirePerm("rbac:manage"), h.ListAdminRoles)
		// 阶段三批次 B：大额/高风险操作审批
		admin.GET("/approvals", requirePerm("approval:read"), h.ListAdminApprovals)
		admin.GET("/approvals/:approval_id", requirePerm("approval:read"), h.GetAdminApproval)
		admin.POST("/approvals/:approval_id/approve", requirePerm("approval:review"), h.ApproveAdminApproval)
		admin.POST("/approvals/:approval_id/reject", requirePerm("approval:review"), h.RejectAdminApproval)
		// 取消允许申请人操作，因此只要求审批读权限；服务端会校验申请人与审批权限。
		admin.POST("/approvals/:approval_id/cancel", requirePerm("approval:read"), h.CancelAdminApproval)
		// 阶段三批次 B：商店/充值订单关单退款与退款单查询
		admin.GET("/shop/orders/:order_id", requirePerm("order:read"), h.GetAdminShopOrder)
		admin.POST("/shop/orders/:order_id/close", requirePerm("order:close"), h.CloseAdminShopOrder)
		admin.POST("/shop/orders/:order_id/refund", requirePerm("order:refund"), h.RefundAdminShopOrder)
		admin.GET("/payment/orders/:order_id", requirePerm("order:read"), h.GetAdminPaymentOrder)
		admin.POST("/payment/orders/:order_id/close", requirePerm("order:close"), h.CloseAdminPaymentOrder)
		admin.POST("/payment/orders/:order_id/refund", requirePerm("order:refund"), h.RefundAdminPaymentOrder)
		admin.GET("/refunds", requirePerm("order:read"), h.ListAdminRefunds)
		// 阶段三批次 B：配置查询、版本历史、发布与回滚
		admin.GET("/configs", requirePerm("config:read"), h.ListAdminConfigs)
		admin.GET("/configs/:config_type/:config_key", requirePerm("config:read"), h.GetAdminConfig)
		admin.GET("/configs/:config_type/:config_key/versions", requirePerm("config:read"), h.ListAdminConfigVersions)
		admin.POST("/configs/:config_type/:config_key/publish", requirePerm("config:write"), h.PublishAdminConfig)
		admin.POST("/configs/:config_type/:config_key/rollback", requirePerm("config:write"), h.RollbackAdminConfig)
		// 阶段三批次 D：社交治理（Boss 管理、聊天删除/举报处理、系统消息）
		admin.GET("/social/bosses", requirePerm("social:read"), h.AdminListBosses)
		admin.POST("/social/bosses", requirePerm("social:write"), h.AdminCreateBoss)
		admin.POST("/social/bosses/:boss_id/settle", requirePerm("social:write"), h.AdminSettleBoss)
		admin.POST("/social/system-messages", requirePerm("social:write"), h.AdminSendSystemMessage)
		admin.DELETE("/social/chat/messages/:message_id", requirePerm("social:write"), h.AdminDeleteChatMessage)
		admin.GET("/social/chat/reports", requirePerm("social:read"), h.AdminListChatReports)
		admin.POST("/social/chat/reports/:report_id/resolve", requirePerm("social:write"), h.AdminResolveChatReport)
		// 阶段三异步竞技场：赛季创建、启停、结算与列表（写操作二次鉴权并记录审计）
		admin.GET("/arena/seasons", requirePerm("ops:read"), h.AdminListArenaSeasons)
		admin.POST("/arena/seasons", requirePerm("ops:write"), h.AdminCreateArenaSeason)
		admin.POST("/arena/seasons/:season_id/status", requirePerm("ops:write"), h.AdminUpdateArenaSeasonStatus)
		admin.POST("/arena/seasons/:season_id/settle", requirePerm("ops:write"), h.AdminSettleArenaSeason)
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
	// 阶段三批次 C：功能开关按当前玩家 Region/白名单/百分比返回可见开关
	sec.GET("/feature-flags", h.ListFeatureFlags)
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

	// 阶段三批次 D：社交（好友/体力互赠、公会、聊天短轮询、Boss），按功能开关灰度。
	friends := sec.Group("/friends", requireFlag("social.friend"))
	friends.POST("/requests", h.SendFriendRequest)
	friends.GET("/requests", h.ListFriendRequests)
	friends.POST("/requests/:request_id/respond", h.RespondFriendRequest)
	friends.GET("", h.ListFriends)
	friends.DELETE("/:friend_id", h.DeleteFriend)
	friends.POST("/block", h.BlockPlayer)
	friends.POST("/unblock", h.UnblockPlayer)
	friends.GET("/blacklist", h.ListBlacklist)
	friends.POST("/gifts", h.SendStaminaGift)
	friends.GET("/gifts", h.ListStaminaGifts)
	friends.POST("/gifts/claim", h.ClaimStaminaGifts)

	guilds := sec.Group("/guilds", requireFlag("social.guild"))
	guilds.POST("", h.CreateGuild)
	guilds.GET("", h.ListGuilds)
	guilds.GET("/my", h.GetMyGuild)
	guilds.POST("/:guild_id/apply", h.ApplyGuild)
	guilds.GET("/applications", h.ListGuildApplications)
	guilds.POST("/applications/:application_id/respond", h.RespondGuildApplication)
	guilds.POST("/leave", h.LeaveGuild)
	guilds.POST("/kick", h.KickGuildMember)
	guilds.POST("/members/role", h.SetGuildMemberRole)
	guilds.POST("/transfer", h.TransferGuildLeader)
	guilds.PATCH("", h.UpdateGuild)
	guilds.POST("/disband", h.DisbandGuild)
	guilds.POST("/donate", h.DonateGuild)

	chat := sec.Group("/chat", requireFlag("social.chat"))
	chat.POST("/messages", h.SendChatMessage)
	chat.GET("/messages", h.ListChatMessages)
	chat.POST("/messages/:message_id/report", h.ReportChatMessage)

	bosses := sec.Group("/bosses", requireFlag("social.boss"))
	bosses.GET("", h.ListBosses)
	bosses.GET("/:boss_id", h.GetBoss)
	bosses.GET("/:boss_id/rank", h.ListBossRank)
	bosses.POST("/:boss_id/challenge", h.StartBossChallenge)

	// 阶段三异步竞技场：真实阵容攻防、赛季积分与战报，按功能开关灰度。
	arena := sec.Group("/arena", requireFlag("arena.pvp"))
	arena.GET("/status", h.GetArenaStatus)
	arena.GET("/defense", h.GetArenaDefense)
	arena.POST("/defense", h.SaveArenaDefense)
	arena.GET("/opponents", h.ListArenaOpponents)
	arena.POST("/challenges", h.StartArenaChallenge)
	arena.GET("/challenges/:challenge_id", h.GetArenaChallenge)
	arena.GET("/reports", h.ListArenaReports)
	arena.GET("/rank", h.GetArenaRank)

	return r
}

// adminAuth 校验管理端请求：优先支持 break-glass 静态 X-Admin-Token，其次校验管理员会话 token。
//
// 认证成功后向 gin.Context 注入真实管理员 ID/用户名/权限集合与安全限流 key，
// 供 handler 透传审计身份和 admin 维度限流使用；不会把明文 token 写入上下文。
func adminAuth(expectedStatic string, adminClient adminv1.AdminClient) gin.HandlerFunc {
	return func(c *gin.Context) {
		staticHeader := c.GetHeader("X-Admin-Token")
		if staticHeader != "" {
			// 静态 token 一旦出现就只按 break-glass 校验，错误时立即拒绝，不回退到会话 token。
			if expectedStatic == "" || subtle.ConstantTimeCompare([]byte(staticHeader), []byte(expectedStatic)) != 1 {
				httpx.Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "admin token required")
				return
			}
			c.Set(httpx.ContextAdminID, int64(0))
			c.Set(httpx.ContextAdminUsername, "admin_token")
			c.Set(httpx.ContextAdminPermissions, []string{"*"})
			c.Set(httpx.ContextAdminStatic, true)
			c.Set(httpx.ContextAdminKey, "static:admin_token")
			c.Next()
			return
		}

		token := handler.AdminBearerToken(c)
		if token == "" {
			httpx.Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "admin authentication required")
			return
		}
		if adminClient == nil {
			httpx.Abort(c, http.StatusServiceUnavailable, errcode.Internal, "admin service unavailable")
			return
		}
		profile, err := adminClient.VerifyAdminSession(c.Request.Context(), &adminv1.VerifyAdminSessionRequest{Token: token})
		if err != nil {
			abortAdminAuthError(c, err)
			return
		}
		if profile == nil || profile.GetId() <= 0 || profile.GetStatus() != "active" {
			httpx.Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "admin session invalid")
			return
		}
		// 限流 key 仅使用管理员 ID 与 token 哈希前缀，避免明文 token 进入指标或日志。
		tokenHash := sha256.Sum256([]byte(token))
		c.Set(httpx.ContextAdminID, profile.GetId())
		c.Set(httpx.ContextAdminUsername, profile.GetUsername())
		c.Set(httpx.ContextAdminPermissions, profile.GetPermissions())
		c.Set(httpx.ContextAdminStatic, false)
		c.Set(httpx.ContextAdminKey, fmt.Sprintf("%d:%x", profile.GetId(), tokenHash[:8]))
		c.Next()
	}
}

// abortAdminAuthError 把会话校验的 gRPC 错误映射为 HTTP 鉴权/可用性响应。
func abortAdminAuthError(c *gin.Context, err error) {
	st, ok := status.FromError(err)
	if ok {
		switch st.Code() {
		case codes.Unauthenticated, codes.InvalidArgument:
			httpx.Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "admin session invalid")
			return
		case codes.PermissionDenied:
			httpx.Abort(c, http.StatusForbidden, errcode.Forbidden, st.Message())
			return
		case codes.Unavailable:
			httpx.Abort(c, http.StatusServiceUnavailable, errcode.Internal, "admin service unavailable")
			return
		}
	}
	httpx.Abort(c, http.StatusServiceUnavailable, errcode.Internal, "admin service unavailable")
}

// requirePerm 校验当前管理员是否具备路由所需权限点；静态 break-glass token 与 "*" 视为全权限。
func requirePerm(required string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if httpx.IsAdminStatic(c) {
			c.Next()
			return
		}
		for _, p := range httpx.AdminPermissions(c) {
			if p == "*" || p == required {
				c.Next()
				return
			}
		}
		httpx.Abort(c, http.StatusForbidden, errcode.Forbidden, "permission "+required+" required")
	}
}
