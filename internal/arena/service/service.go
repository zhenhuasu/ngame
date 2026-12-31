// Package service 实现 arena 服务的业务逻辑与 gRPC 接口。
//
// 异步竞技场采用“真实阵容攻防 + 客户端模拟 + 服务端强制重放”的模式：
//   - 防守方在赛季内保存版本化防守快照，塔等级以 inventory 真实数据为准；
//   - 挑战开局由 arena 生成完整有效的 engine.Config（Mode=arena，含防守快照），
//     锁定进 battle 战斗态，结算时 battle 强制完整重放并发布 arena.challenge_settled；
//   - arena 消费该事件（durable consumer、DB 唯一键幂等）更新积分、战报与 Redis ZSet；
//   - 赛季结算由分布式锁选主，奖励先落幂等记录再调用 wallet/player/inventory 发奖。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/engine"
	"ngame/internal/arena/model"
	"ngame/internal/arena/repo"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/metrics"
)

// Service 实现 arena.v1.Arena 服务。
type Service struct {
	arenav1.UnimplementedArenaServer

	repo      *repo.Repository
	rdb       redis.UniversalClient
	ids       *idgen.Snowflake
	wallet    walletv1.WalletClient
	configCli configv1.ConfigClient
	battle    battlev1.BattleClient
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	admin     adminv1.AdminClient
	mq        broker.Broker
	cfg       config.ArenaConfig
	logger    *zap.Logger

	// now 允许单测注入固定时钟，验证赛季窗口与每日次数；线上始终为 time.Now。
	now func() time.Time
}

// New 构造竞技场服务；下游客户端为 nil 时对应能力返回明确错误或降级。
func New(
	r *repo.Repository,
	rdb redis.UniversalClient,
	ids *idgen.Snowflake,
	wallet walletv1.WalletClient,
	configCli configv1.ConfigClient,
	battle battlev1.BattleClient,
	player playerv1.PlayerClient,
	inventory inventoryv1.InventoryClient,
	admin adminv1.AdminClient,
	mq broker.Broker,
	cfg config.ArenaConfig,
	logger *zap.Logger,
) *Service {
	if ids == nil {
		ids = idgen.NewSnowflake(0)
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{
		repo:      r,
		rdb:       rdb,
		ids:       ids,
		wallet:    wallet,
		configCli: configCli,
		battle:    battle,
		player:    player,
		inventory: inventory,
		admin:     admin,
		mq:        mq,
		cfg:       normalizeConfig(cfg),
		logger:    logger,
		now:       time.Now,
	}
}

// normalizeConfig 为未配置字段补齐安全默认值，默认值与产品规则一致：
// 挑战胜 +20、败 -10（保底 0）；防守成功 +5，每日防守收益上限 50。
func normalizeConfig(c config.ArenaConfig) config.ArenaConfig {
	if c.SettlementIntervalSeconds <= 0 {
		c.SettlementIntervalSeconds = 5
	}
	if c.SettlementLockTTLSeconds <= 0 {
		c.SettlementLockTTLSeconds = 30
	}
	if c.DefaultDailyChallenges <= 0 {
		c.DefaultDailyChallenges = 10
	}
	if c.DefaultWinPoints == 0 {
		c.DefaultWinPoints = 20
	}
	if c.DefaultLosePoints == 0 {
		c.DefaultLosePoints = -10
	}
	if c.DefaultLosePoints > 0 {
		// 管理端/配置误填正数时仍按扣分语义处理，避免失败反而加分。
		c.DefaultLosePoints = -c.DefaultLosePoints
	}
	if c.DefaultDefenseWinPoints <= 0 {
		c.DefaultDefenseWinPoints = 5
	}
	if c.DefaultDefenseDailyCap <= 0 {
		c.DefaultDefenseDailyCap = 50
	}
	if c.InitialRating <= 0 {
		c.InitialRating = 1000
	}
	if c.OpponentCount <= 0 {
		c.OpponentCount = 5
	}
	if c.LeaderboardSize <= 0 {
		c.LeaderboardSize = 100
	}
	if c.TowerHPBase <= 0 {
		c.TowerHPBase = 400
	}
	if c.TowerHPPerLevel <= 0 {
		c.TowerHPPerLevel = 100
	}
	if c.DeployCooldownTicks <= 0 {
		c.DeployCooldownTicks = 3
	}
	if c.DefenderSkillIntervalTicks <= 0 {
		c.DefenderSkillIntervalTicks = 100
	}
	if c.UnitMaxAlive <= 0 {
		c.UnitMaxAlive = 10
	}
	if c.UnitAttackIntervalTicks <= 0 {
		c.UnitAttackIntervalTicks = 10
	}
	if c.UnitAttackRange <= 0 {
		c.UnitAttackRange = 250 * engine.Scale
	}
	if c.AnomalyMinSamples <= 0 {
		c.AnomalyMinSamples = 20
	}
	if c.AnomalyWinRatePercent <= 0 || c.AnomalyWinRatePercent > 100 {
		c.AnomalyWinRatePercent = 95
	}
	if c.AnomalyFastWinTicks <= 0 {
		c.AnomalyFastWinTicks = 20
	}
	return c
}

// today 返回服务端本地日期键，每日挑战次数与防守收益上限均以此为准。
func (s *Service) today() string {
	return s.now().Format("20060102")
}

// dayRange 返回指定时间所在自然日的起止边界，用于统计当日防守收益。
func dayRange(t time.Time) (time.Time, time.Time) {
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return start, start.AddDate(0, 0, 1)
}

// normalizeLimit 收敛分页 limit，避免客户端传入超大值。
func normalizeLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

// resolveSeason 解析目标赛季；seasonID=0 时优先返回当前时间窗内的 active 赛季，
// 其次退回最新的 active 赛季（供展示用，是否可挑战由调用方按 IsActiveAt 判断）。
func (s *Service) resolveSeason(ctx context.Context, seasonID int64) (*model.Season, error) {
	if seasonID > 0 {
		season, err := s.repo.GetSeason(ctx, seasonID)
		if err != nil {
			return nil, status.Error(codes.Internal, "query season failed")
		}
		if season == nil {
			return nil, status.Error(codes.NotFound, "season not found")
		}
		return season, nil
	}
	seasons, err := s.repo.ListSeasons(ctx, true)
	if err != nil {
		return nil, status.Error(codes.Internal, "list seasons failed")
	}
	if len(seasons) == 0 {
		return nil, status.Error(codes.NotFound, "no active arena season")
	}
	nowUnix := s.now().Unix()
	for i := range seasons {
		if seasons[i].IsActiveAt(nowUnix) {
			return &seasons[i], nil
		}
	}
	return &seasons[0], nil
}

// requireChallengeSeason 解析并要求赛季当前处于可挑战时间窗内。
func (s *Service) requireChallengeSeason(ctx context.Context, seasonID int64) (*model.Season, error) {
	season, err := s.resolveSeason(ctx, seasonID)
	if err != nil {
		return nil, err
	}
	if !season.IsActiveAt(s.now().Unix()) {
		return nil, status.Error(codes.FailedPrecondition, "arena season not active")
	}
	return season, nil
}

// ensureRating 幂等确保玩家赛季积分记录存在并返回。
func (s *Service) ensureRating(ctx context.Context, seasonID, playerID int64) (*model.PlayerRating, error) {
	row, err := s.repo.EnsureRating(ctx, seasonID, playerID, s.cfg.InitialRating, s.now())
	if err != nil {
		return nil, status.Error(codes.Internal, "ensure rating failed")
	}
	if row == nil {
		return nil, status.Error(codes.Internal, "rating missing after ensure")
	}
	return row, nil
}

// ratingRank 计算玩家在赛季中的名次（同分按 player_id 升序，与榜单一致）。
func (s *Service) ratingRank(ctx context.Context, row *model.PlayerRating) (int32, error) {
	higher, err := s.repo.CountHigherRating(ctx, row.SeasonID, row.PlayerID, row.Rating)
	if err != nil {
		return 0, err
	}
	return int32(higher) + 1, nil
}

// leaderboardKey 返回赛季积分 ZSet 的 Redis key。
func leaderboardKey(seasonID int64) string {
	return fmt.Sprintf("arena:season:%d:rank", seasonID)
}

// updateLeaderboard 将玩家最新积分同步到 Redis ZSet（失败仅告警，不阻断结算，DB 为权威）。
func (s *Service) updateLeaderboard(ctx context.Context, seasonID int64, ratings ...*model.PlayerRating) {
	if s.rdb == nil {
		return
	}
	members := make([]redis.Z, 0, len(ratings))
	for _, r := range ratings {
		if r == nil || r.SeasonID != seasonID {
			continue
		}
		members = append(members, redis.Z{
			Score:  float64(r.Rating),
			Member: strconv.FormatInt(r.PlayerID, 10),
		})
	}
	if len(members) == 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.rdb.ZAdd(callCtx, leaderboardKey(seasonID), members...).Err(); err != nil {
		metrics.ArenaDependencyDegradedTotal.WithLabelValues("redis").Inc()
		s.logger.Warn("update arena leaderboard failed", zap.Int64("season_id", seasonID), zap.Error(err))
	}
}

// stageConfig 从 config 服务读取指定关卡最新配置；失败返回 gRPC 状态错误。
func (s *Service) stageConfig(ctx context.Context, stageID int32) (*engine.Config, int32, error) {
	if s.configCli == nil {
		return nil, 0, status.Error(codes.Unavailable, "config service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.configCli.GetStage(callCtx, &configv1.GetStageRequest{StageId: stageID})
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
			return nil, 0, status.Error(codes.NotFound, "arena stage config not found")
		}
		return nil, 0, status.Error(codes.Unavailable, "config service unavailable")
	}
	var cfg engine.Config
	if err := json.Unmarshal([]byte(reply.GetConfigJson()), &cfg); err != nil {
		return nil, 0, status.Error(codes.Internal, "invalid arena stage config")
	}
	return &cfg, reply.GetVersion(), nil
}

// authorizeAdmin 对 operator_id>0 的写操作调用 admin 服务二次校验权限；
// 静态 break-glass 调用（operator_id=0）沿用网关层权限校验，不再远程校验。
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

// recordAdminAudit 将竞技场管理端操作写入 admin_audit_log；审计失败只记日志，不改变业务结果。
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
		s.logger.Warn("record arena admin audit failed",
			zap.String("action", action), zap.Error(err))
	}
}

// publishRisk 发布风控事件并打点；事件投递失败不影响结算结果。
func (s *Service) publishRisk(ctx context.Context, eventType, severity string, playerID int64, battleID, detail string) {
	if s.mq == nil {
		return
	}
	payload, err := json.Marshal(event.RiskEvent{
		EventType: eventType, PlayerID: playerID, BattleID: battleID,
		Severity: severity, Detail: detail, CreatedAt: s.now().Unix(),
	})
	if err != nil {
		metrics.ArenaRiskEventsTotal.WithLabelValues("publish_failed").Inc()
		return
	}
	if err := s.mq.Publish(ctx, event.SubjectRiskEvent, strconv.FormatInt(playerID, 10), payload); err != nil {
		metrics.ArenaRiskEventsTotal.WithLabelValues("publish_failed").Inc()
		s.logger.Warn("publish arena risk event failed",
			zap.String("event_type", eventType), zap.Error(err))
	}
}

// randomSeed 使用雪花 ID + 当前时间混合生成挑战 seed；seed 仅用于引擎确定性随机，
// 并在挑战记录中持久化，重复事件/重放不会改变结果。
func (s *Service) randomSeed() uint64 {
	v := uint64(s.ids.Next())
	return v ^ uint64(s.now().UnixNano())>>1
}

// isAlreadyExists 判断 gRPC 错误是否为唯一键冲突。
func isAlreadyExists(err error) bool {
	var st interface{ GRPCStatus() *status.Status }
	if errors.As(err, &st) && st.GRPCStatus() != nil {
		return st.GRPCStatus().Code() == codes.AlreadyExists
	}
	return false
}

// truncate 截断摘要文本，避免超过列长度导致写库失败。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// normalizeRole 归一化战报查询角色。
func normalizeRole(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "attacker":
		return "attacker"
	case "defender":
		return "defender"
	default:
		return ""
	}
}
