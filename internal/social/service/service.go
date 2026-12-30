// Package service 实现 social 服务的业务逻辑与 gRPC 接口。
//
// 社交服务承载好友/体力互赠、公会、助战、聊天短轮询与 Boss 玩法。
// 设计原则：
//   - 非核心链路：依赖异常时列表类接口降级返回空，不阻断登录/战斗/支付；
//   - 写操作幂等：好友/赠礼/捐献/聊天/伤害/奖励都带业务幂等键或唯一索引；
//   - 资金强一致：体力、金币、Boss 奖励统一调用 wallet/player 已有幂等接口，
//     不在 social 本地维护资金余额；
//   - Boss 血量以 Redis Lua 原子更新 + DB 快照双写，结算由分布式锁选主。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/model"
	"ngame/internal/social/repo"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/idgen"
	"ngame/pkg/metrics"
)

// Service 实现 social.v1.Social 服务。
type Service struct {
	socialv1.UnimplementedSocialServer

	repo      *repo.Repository
	rdb       redis.UniversalClient
	ids       *idgen.Snowflake
	wallet    walletv1.WalletClient
	configCli configv1.ConfigClient
	battle    battlev1.BattleClient
	player    playerv1.PlayerClient
	account   accountv1.AccountClient
	admin     adminv1.AdminClient
	inventory inventoryv1.InventoryClient
	mq        broker.Broker
	cfg       config.SocialConfig
	logger    *zap.Logger

	// now 允许单测注入固定时钟，验证每日次数/结束时间窗口；线上始终为 time.Now。
	now func() time.Time
}

// New 构造社交服务；任何下游客户端为 nil 时对应能力按降级路径处理。
func New(
	r *repo.Repository,
	rdb redis.UniversalClient,
	ids *idgen.Snowflake,
	wallet walletv1.WalletClient,
	configCli configv1.ConfigClient,
	battle battlev1.BattleClient,
	player playerv1.PlayerClient,
	account accountv1.AccountClient,
	admin adminv1.AdminClient,
	inventory inventoryv1.InventoryClient,
	mq broker.Broker,
	cfg config.SocialConfig,
	logger *zap.Logger,
) *Service {
	if ids == nil {
		ids = idgen.NewSnowflake(0)
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	cfg = normalizeConfig(cfg)
	return &Service{
		repo:      r,
		rdb:       rdb,
		ids:       ids,
		wallet:    wallet,
		configCli: configCli,
		battle:    battle,
		player:    player,
		account:   account,
		admin:     admin,
		inventory: inventory,
		mq:        mq,
		cfg:       cfg,
		logger:    logger,
		now:       time.Now,
	}
}

// normalizeConfig 补齐未配置或非法配置的社交默认值。
//
// 配置中心/本地 YAML 漏项时不能让限额变为 0 导致玩法完全不可用，
// 因此所有数值都在这里收敛到安全默认值；敏感词为空时使用内置基础词表。
func normalizeConfig(c config.SocialConfig) config.SocialConfig {
	if c.FriendMaxCount <= 0 {
		c.FriendMaxCount = 200
	}
	if c.FriendRequestDailyLimit <= 0 {
		c.FriendRequestDailyLimit = 50
	}
	if c.FriendGiftAmount <= 0 {
		c.FriendGiftAmount = 5
	}
	if c.FriendGiftDailySendLimit <= 0 {
		c.FriendGiftDailySendLimit = 10
	}
	if c.FriendGiftDailyReceiveLimit <= 0 {
		c.FriendGiftDailyReceiveLimit = 20
	}
	if c.GuildMaxMembers <= 0 {
		c.GuildMaxMembers = 50
	}
	if c.GuildDonateGold <= 0 {
		c.GuildDonateGold = 1000
	}
	if c.GuildDonateExp <= 0 {
		c.GuildDonateExp = 100
	}
	if c.GuildDonateContribution <= 0 {
		c.GuildDonateContribution = 100
	}
	if c.GuildExpPerLevel <= 0 {
		c.GuildExpPerLevel = 1000
	}
	if c.ChatMaxLength <= 0 {
		c.ChatMaxLength = 200
	}
	if c.ChatRateLimitPerMinute <= 0 {
		c.ChatRateLimitPerMinute = 20
	}
	if c.ChatRecentCacheSize <= 0 {
		c.ChatRecentCacheSize = 200
	}
	if c.ChatRetentionDays <= 0 {
		c.ChatRetentionDays = 30
	}
	if len(c.ChatSensitiveWords) == 0 {
		c.ChatSensitiveWords = []string{
			"管理员", "官方", "客服", "外挂", "作弊", "代充", "刷钻", "赌博", "色情",
			"admin", "fuck", "shit", "bitch",
		}
	}
	if c.AssistDefaultDailyLimit <= 0 {
		c.AssistDefaultDailyLimit = 3
	}
	if c.BossSettleIntervalSeconds <= 0 {
		c.BossSettleIntervalSeconds = 5
	}
	if c.BossChallengeDailyLimit <= 0 {
		c.BossChallengeDailyLimit = 10
	}
	if c.BossRankSize <= 0 {
		c.BossRankSize = 50
	}
	return c
}

// today 返回服务端本地时区的日期键；客户端传时间不可信，所有每日限额以此为准。
func (s *Service) today() string {
	return s.now().Format("20060102")
}

// dayRange 返回某日 00:00:00 到次日 00:00:00 的时间边界，用于按时间范围统计/清理。
func dayRange(t time.Time) (time.Time, time.Time) {
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return start, start.AddDate(0, 0, 1)
}

// normalizeLimit 收敛分页 limit，避免客户端传入超大值打爆数据库。
func normalizeLimit(limit, def, max int32) int {
	if limit <= 0 {
		return int(def)
	}
	if limit > max {
		return int(max)
	}
	return int(limit)
}

// validateMessage 校验并归一化文本内容：去首尾空白、长度、控制字符、敏感词。
func (s *Service) validateMessage(raw, field string, minRunes, maxRunes int) (string, string) {
	content := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(content)
	if n < minRunes {
		return "", field + " is empty"
	}
	if n > maxRunes {
		return "", field + " too long"
	}
	for _, r := range content {
		if unicode.IsControl(r) {
			return "", field + " contains control characters"
		}
	}
	lower := strings.ToLower(content)
	for _, word := range s.cfg.ChatSensitiveWords {
		w := strings.ToLower(strings.TrimSpace(word))
		if w != "" && strings.Contains(lower, w) {
			return "", field + " contains sensitive words"
		}
	}
	return content, ""
}

// incrWithTTL 是 Redis 原子递增并首次设置过期的 Lua 脚本，
// 避免 INCR 与 EXPIRE 之间进程宕机导致计数 key 永不过期。
var incrWithTTL = redis.NewScript(`
local cur = redis.call('INCR', KEYS[1])
if cur == 1 then
  redis.call('EXPIRE', KEYS[1], ARGV[1])
end
return cur
`)

// allowRedisQuota 用 Redis 做每日配额快速拒绝；Redis 不可用时降级放行，由 DB 唯一键/计数兜底。
func (s *Service) allowRedisQuota(ctx context.Context, key string, limit, ttlSeconds int) (bool, error) {
	if s.rdb == nil || limit <= 0 {
		return true, nil
	}
	res, err := incrWithTTL.Run(ctx, s.rdb, []string{key}, ttlSeconds).Int()
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
		return true, err
	}
	return res <= limit, nil
}

// authorizeAdmin 调用 admin 服务做服务端权限二次校验。
//
// operator_id=0 代表静态 break-glass token 或内部任务，沿用 admin 服务约定放行；
// 携带会话管理员时必须二次校验，防止绕过网关直调内部 gRPC 越权。
func (s *Service) authorizeAdmin(ctx context.Context, operatorID int64, operator, permission string) error {
	if operatorID <= 0 {
		return nil
	}
	if s.admin == nil {
		return status.Error(codes.Unavailable, "admin service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.admin.AuthorizeAdmin(callCtx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operatorID, Operator: operator, Permission: permission,
	})
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
			return status.Error(codes.PermissionDenied, "permission "+permission+" required")
		}
		return status.Error(codes.Unavailable, "authorize admin failed")
	}
	if !reply.GetOk() {
		return status.Error(codes.PermissionDenied, "permission "+permission+" required")
	}
	return nil
}

// recordAdminAudit 将社交管理端写操作补写 admin_audit_log；审计失败只记日志，不改变业务结果。
func (s *Service) recordAdminAudit(ctx context.Context, action, targetType string, targetID int64, operator string, operatorID int64, requestID string, params map[string]any, opErr error) {
	if s.admin == nil {
		return
	}
	result := "success"
	errMsg := ""
	if opErr != nil {
		result = "failed"
		errMsg = opErr.Error()
	}
	body := "{}"
	if len(params) > 0 {
		if raw, err := json.Marshal(params); err == nil {
			body = string(raw)
		}
	}
	// 审计写入脱离请求取消，避免客户端断开导致成功操作漏审计。
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := s.admin.RecordAudit(auditCtx, &adminv1.RecordAuditRequest{
		Action: action, TargetType: targetType, TargetId: targetID,
		Operator: operator, OperatorId: operatorID, ParamsJson: body,
		Result: result, ErrorMessage: errMsg, RequestId: requestID,
	}); err != nil {
		s.logger.Warn("record social admin audit failed",
			zap.String("action", action), zap.Error(err))
	}
}

// accountStatus 查询账号封禁与禁言状态。
//
// 返回 (muted bool, err error)；account 服务异常时返回 error，由调用方决定降级。
func (s *Service) accountStatus(ctx context.Context, playerID int64) (bool, error) {
	if s.account == nil {
		return false, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	sess, err := s.account.GetSession(callCtx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil {
		return false, err
	}
	if !sess.GetExists() {
		return false, status.Error(codes.NotFound, "account not found")
	}
	if sess.GetStatus() != 0 {
		return false, status.Error(codes.PermissionDenied, "account banned")
	}
	return sess.GetMuteUntil() > s.now().Unix(), nil
}

// playerName 查询玩家昵称；失败时回退为空字符串，不影响列表返回。
func (s *Service) playerName(ctx context.Context, playerID int64) string {
	if s.player == nil || playerID <= 0 {
		return ""
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	profile, err := s.player.GetProfile(callCtx, &playerv1.GetProfileRequest{PlayerId: playerID})
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("player").Inc()
		return ""
	}
	return profile.GetNickname()
}

// isFriend 判断好友关系，查询异常按 false 处理并打点。
func (s *Service) isFriend(ctx context.Context, a, b int64) bool {
	ok, err := s.repo.AreFriends(ctx, a, b)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return false
	}
	return ok
}

// blockedEither 判断双方是否存在任一方拉黑。
func (s *Service) blockedEither(ctx context.Context, a, b int64) bool {
	x, err := s.repo.IsBlacklisted(ctx, a, b)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return false
	}
	y, err := s.repo.IsBlacklisted(ctx, b, a)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return false
	}
	return x || y
}

// isUnavailable 判断错误是否属于依赖不可用，用于列表降级决策。
func isUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if st, ok := status.FromError(err); ok && (st.Code() == codes.Unavailable || st.Code() == codes.DeadlineExceeded) {
		return true
	}
	return false
}

// friendRequestPB 将好友申请模型转换为 proto。
func friendRequestPB(r *model.FriendRequest) *socialv1.FriendRequestInfo {
	if r == nil {
		return nil
	}
	return &socialv1.FriendRequestInfo{
		Id:           r.ID,
		FromPlayerId: r.FromPlayerID,
		ToPlayerId:   r.ToPlayerID,
		Message:      r.Message,
		Status:       r.Status,
		CreatedAt:    r.CreatedAt.Unix(),
		UpdatedAt:    r.UpdatedAt.Unix(),
	}
}

// itoa 将玩家/业务 ID 转为字符串，用于拼接幂等键与 Redis 配额键。
func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// gormNotFound 返回仓储层“记录不存在”的哨兵错误，便于业务层区分资源缺失与数据库故障。
func gormNotFound() error { return gorm.ErrRecordNotFound }

// playerProfile 查询玩家基础资料；失败时打降级点并返回 nil，由调用方决定是否忽略。
func (s *Service) playerProfile(ctx context.Context, playerID int64) (*playerv1.PlayerProfile, error) {
	if s.player == nil || playerID <= 0 {
		return nil, status.Error(codes.Unavailable, "player service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	profile, err := s.player.GetProfile(callCtx, &playerv1.GetProfileRequest{PlayerId: playerID})
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("player").Inc()
		return nil, err
	}
	return profile, nil
}
