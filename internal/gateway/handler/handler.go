// Package handler 实现网关的 HTTP 处理器，负责协议转换与错误映射。
package handler

import (
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	presencev1 "ngame/api/gen/go/presence/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/governance"
	"ngame/internal/gateway/session"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// Handlers 持有所有下游客户端、风控配置与日志器。
type Handlers struct {
	Account   accountv1.AccountClient
	Admin     adminv1.AdminClient
	Player    playerv1.PlayerClient
	Config    configv1.ConfigClient
	Battle    battlev1.BattleClient
	Rank      rankv1.RankClient
	Presence  presencev1.PresenceClient
	Inventory inventoryv1.InventoryClient
	Mail      mailv1.MailClient
	Payment   paymentv1.PaymentClient
	Wallet    walletv1.WalletClient
	Shop      shopv1.ShopClient
	Social    socialv1.SocialClient
	Arena     arenav1.ArenaClient
	Risk      config.RiskConfig
	// Session 为可选的会话版本校验器；启用时登出后需清理其本地/Redis 缓存。
	Session *session.Validator
	// Redis 为可选共享客户端，用于功能开关短缓存；router.New 会按需注入 Governance。
	Redis      redis.UniversalClient
	Governance *governance.Governor
	Logger     *zap.Logger
}

// New 从客户端集合构造处理器。
func New(c *client.Clients, riskCfg config.RiskConfig, sessionValidator *session.Validator, logger *zap.Logger) *Handlers {
	return &Handlers{
		Account:   c.Account,
		Admin:     c.Admin,
		Player:    c.Player,
		Config:    c.Config,
		Battle:    c.Battle,
		Rank:      c.Rank,
		Presence:  c.Presence,
		Inventory: c.Inventory,
		Mail:      c.Mail,
		Payment:   c.Payment,
		Wallet:    c.Wallet,
		Shop:      c.Shop,
		Social:    c.Social,
		Arena:     c.Arena,
		Risk:      riskCfg,
		Session:   sessionValidator,
		Logger:    logger,
	}
}

// fail 将 gRPC 状态码映射为统一业务错误响应。
func fail(c *gin.Context, err error) {
	st, ok := status.FromError(err)
	if !ok {
		httpx.Fail(c, errcode.Internal, "internal error")
		return
	}
	switch st.Code() {
	case codes.InvalidArgument:
		httpx.Fail(c, errcode.InvalidArgument, st.Message())
	case codes.Unauthenticated:
		httpx.Fail(c, errcode.Unauthorized, st.Message())
	case codes.PermissionDenied:
		httpx.Fail(c, errcode.Forbidden, st.Message())
	case codes.NotFound:
		httpx.Fail(c, errcode.NotFound, st.Message())
	case codes.AlreadyExists, codes.FailedPrecondition, codes.Aborted:
		httpx.Fail(c, errcode.Conflict, st.Message())
	case codes.ResourceExhausted:
		// 账号登录锁定等限流类错误使用 42900 业务码，保持 HTTP 200 统一响应约定。
		httpx.Fail(c, errcode.TooManyRequests, st.Message())
	case codes.Unavailable:
		// 熔断打开或下游不可用统一映射为服务暂不可用
		httpx.Fail(c, errcode.Internal, "service unavailable")
	default:
		httpx.Fail(c, errcode.Internal, "internal error")
	}
}

// itemRewardsJSON 将奖励道具统一转换为接口响应结构。
func itemRewardsJSON(items []*playerv1.ItemReward) []gin.H {
	out := make([]gin.H, 0, len(items))
	for _, it := range items {
		out = append(out, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
	}
	return out
}
