package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	battlev1 "ngame/api/gen/go/battle/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/model"
	"ngame/internal/social/repo"
	"ngame/pkg/event"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
	"ngame/pkg/opsauth"
	"ngame/pkg/reward"
)

// Boss HP/排行在 Redis 中的键前缀。DB 保存 HP 快照，Redis 异常时降级读取 DB。
const (
	bossHPKeyPrefix   = "social:boss:hp:"
	bossRankKeyPrefix = "social:boss:rank:"
	bossStateTTL      = 7 * 24 * 3600
)

// bossUpdateScript 原子同步 Boss HP 快照与伤害排行。
//
// HP 只允许下调（取当前 Redis 值与新值较小者），避免乱序/重试把血量回写变大；
// 排行使用 ZINCRBY 按玩家累计伤害。两条命令在同一 Lua 脚本内执行避免半更新。
var bossUpdateScript = newBossLua()

// bossReward 是 Boss 奖励配置结构；在 pkg/reward 基础上扩展体力字段。
type bossReward struct {
	Gold    int64         `json:"gold,omitempty"`
	Diamond int64         `json:"diamond,omitempty"`
	Exp     int64         `json:"exp,omitempty"`
	Stamina int64         `json:"stamina,omitempty"`
	Items   []reward.Item `json:"items,omitempty"`
}

// isEmpty 判断奖励是否为空，空奖励不生成奖励记录。
func (r bossReward) isEmpty() bool {
	return r.Gold <= 0 && r.Diamond <= 0 && r.Exp <= 0 && r.Stamina <= 0 && len(r.Items) == 0
}

// parseBossReward 解析奖励 JSON；空字符串视为空奖励，格式错误返回 error 供管理端校验。
func parseBossReward(raw string) (bossReward, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return bossReward{}, nil
	}
	var r bossReward
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return bossReward{}, err
	}
	if r.Gold < 0 || r.Diamond < 0 || r.Exp < 0 || r.Stamina < 0 {
		return bossReward{}, errors.New("reward amount must be non-negative")
	}
	for _, it := range r.Items {
		if it.ItemID <= 0 || it.Count <= 0 {
			return bossReward{}, errors.New("reward item_id/count must be positive")
		}
	}
	return r, nil
}

// parseRankRewards 解析排行奖励配置，支持 map[rankKey]reward：
// key 可为精确名次 "1"、区间 "1-3" 或默认档 "default"。
func parseRankRewards(raw string) (map[string]bossReward, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]bossReward{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	out := make(map[string]bossReward, len(m))
	for k, v := range m {
		r, err := parseBossReward(string(v))
		if err != nil {
			return nil, fmt.Errorf("rank %s reward: %w", k, err)
		}
		out[strings.TrimSpace(k)] = r
	}
	return out, nil
}

// rankRewardFor 按名次匹配排行奖励：精确 key 优先，其次区间 key，最后 default。
func rankRewardFor(rewards map[string]bossReward, rank int) (bossReward, bool) {
	if r, ok := rewards[strconv.Itoa(rank)]; ok && !r.isEmpty() {
		return r, true
	}
	for key, r := range rewards {
		if r.isEmpty() || key == "default" {
			continue
		}
		parts := strings.Split(key, "-")
		if len(parts) != 2 {
			continue
		}
		lo, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		hi, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 == nil && err2 == nil && lo <= rank && rank <= hi {
			return r, true
		}
	}
	if r, ok := rewards["default"]; ok && !r.isEmpty() {
		return r, true
	}
	return bossReward{}, false
}

// ListBosses 列出玩家可见的活跃/近期 Boss（世界 Boss + 所在公会 Boss）。
func (s *Service) ListBosses(ctx context.Context, req *socialv1.ListBossesRequest) (*socialv1.ListBossesReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 20, 100)
	var guildID int64
	if member, err := s.repo.GetGuildMember(ctx, req.GetPlayerId()); err == nil && member != nil {
		guildID = member.GuildID
	}
	rows, err := s.repo.ListVisibleBosses(ctx, guildID, "", limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListBossesReply{}, nil
	}
	out := make([]*socialv1.BossInfo, 0, len(rows))
	for i := range rows {
		out = append(out, s.bossPB(ctx, &rows[i]))
	}
	return &socialv1.ListBossesReply{Bosses: out}, nil
}

// GetBoss 查询指定 Boss 详情，校验公会可见性。
func (s *Service) GetBoss(ctx context.Context, req *socialv1.GetBossRequest) (*socialv1.BossInfo, error) {
	if req.GetPlayerId() <= 0 || req.GetBossId() == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and boss_id required")
	}
	boss, err := s.repo.GetBoss(ctx, req.GetBossId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query boss failed", err)
	}
	if boss == nil {
		return nil, status.Error(codes.NotFound, "boss not found")
	}
	if err := s.checkBossVisible(ctx, req.GetPlayerId(), boss); err != nil {
		return nil, err
	}
	return s.bossPB(ctx, boss), nil
}

// checkBossVisible 校验玩家是否可见公会专属 Boss。
func (s *Service) checkBossVisible(ctx context.Context, playerID int64, boss *model.BossInstance) error {
	if boss.Scope != "guild" {
		return nil
	}
	if playerID <= 0 {
		return status.Error(codes.PermissionDenied, "guild boss requires guild membership")
	}
	member, err := s.repo.GetGuildMember(ctx, playerID)
	if err != nil {
		return errs.Internal(ctx, s.logger, "query guild membership failed", err)
	}
	if member == nil || member.GuildID != boss.GuildID {
		return status.Error(codes.PermissionDenied, "not a member of this guild")
	}
	return nil
}

// ListBossRank 查询 Boss 伤害排行：优先 Redis ZSet，缺失/异常时回退 DB 聚合。
func (s *Service) ListBossRank(ctx context.Context, req *socialv1.ListBossRankRequest) (*socialv1.ListBossRankReply, error) {
	if req.GetBossId() == "" {
		return nil, status.Error(codes.InvalidArgument, "boss_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	if limit > s.cfg.BossRankSize {
		limit = s.cfg.BossRankSize
	}
	if s.rdb != nil {
		zs, err := s.rdb.ZRevRangeWithScores(ctx, bossRankKeyPrefix+req.GetBossId(), 0, int64(limit-1)).Result()
		if err != nil {
			metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
		} else if len(zs) > 0 {
			out := make([]*socialv1.BossRankEntry, 0, len(zs))
			for i, z := range zs {
				playerID, _ := strconv.ParseInt(fmt.Sprint(z.Member), 10, 64)
				out = append(out, &socialv1.BossRankEntry{
					Rank: int32(i + 1), PlayerId: playerID, Damage: int64(z.Score),
				})
			}
			return &socialv1.ListBossRankReply{Entries: out}, nil
		}
	}
	rows, err := s.repo.ListBossDamageRank(ctx, req.GetBossId(), limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListBossRankReply{}, nil
	}
	out := make([]*socialv1.BossRankEntry, 0, len(rows))
	for i, row := range rows {
		out = append(out, &socialv1.BossRankEntry{
			Rank: int32(i + 1), PlayerId: row.PlayerID, Damage: row.Damage,
		})
	}
	return &socialv1.ListBossRankReply{Entries: out}, nil
}

// StartBossChallenge 校验 Boss 状态/时间窗/次数后，通过 battle.Start 创建一场归属 Boss 的战斗。
//
// Boss 伤害不在开局计算，必须等待 battle.settled(verified=true) 由服务端按公式换算，
// 客户端无法直接上报伤害；battle_id 在结算事件中作为幂等键避免重复扣血。
func (s *Service) StartBossChallenge(ctx context.Context, req *socialv1.StartBossChallengeRequest) (*socialv1.StartBossChallengeReply, error) {
	playerID := req.GetPlayerId()
	bossID := req.GetBossId()
	if playerID <= 0 || bossID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and boss_id required")
	}
	boss, err := s.repo.GetBoss(ctx, bossID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query boss failed", err)
	}
	if boss == nil {
		return nil, status.Error(codes.NotFound, "boss not found")
	}
	if err := s.checkBossVisible(ctx, playerID, boss); err != nil {
		return nil, err
	}
	if boss.Status != repo.BossStatusActive {
		return nil, status.Error(codes.FailedPrecondition, "boss is not active")
	}
	nowUnix := s.now().Unix()
	if boss.StartAt > 0 && nowUnix < boss.StartAt {
		return nil, status.Error(codes.FailedPrecondition, "boss not started")
	}
	if boss.EndAt > 0 && nowUnix >= boss.EndAt {
		return nil, status.Error(codes.FailedPrecondition, "boss ended")
	}
	if s.battle == nil {
		return nil, status.Error(codes.Unavailable, "battle service unavailable")
	}
	limit := boss.MaxChallengesPerDay
	if limit <= 0 {
		limit = int32(s.cfg.BossChallengeDailyLimit)
	}
	date := s.today()
	// Redis 先快速占一次配额，避免并发开局同时穿透到 DB；失败时归还。
	quotaKey := "quota:boss_challenge:" + bossID + ":" + itoa(playerID) + ":" + date
	quotaHeld := false
	if s.rdb != nil {
		if res, err := incrWithTTL.Run(ctx, s.rdb, []string{quotaKey}, 86400).Int(); err != nil {
			metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
		} else if res > int(limit) {
			metrics.SocialBossDamageTotal.WithLabelValues("rejected").Inc()
			return nil, status.Error(codes.ResourceExhausted, "boss challenge daily limit reached")
		} else {
			quotaHeld = true
		}
	}
	count, err := s.repo.CountBossChallengesByDate(ctx, bossID, playerID, date)
	if err != nil {
		s.releaseRedisQuota(ctx, quotaKey, quotaHeld)
		return nil, errs.Internal(ctx, s.logger, "count boss challenges failed", err)
	}
	if count >= int64(limit) {
		s.releaseRedisQuota(ctx, quotaKey, quotaHeld)
		metrics.SocialBossDamageTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "boss challenge daily limit reached")
	}
	challengeID64 := s.ids.Next()
	challengeID := strconv.FormatInt(challengeID64, 10)
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	reply, err := s.battle.Start(callCtx, &battlev1.StartRequest{
		PlayerId: playerID, StageId: boss.StageID, BossId: bossID, ChallengeId: challengeID,
	})
	cancel()
	if err != nil {
		s.releaseRedisQuota(ctx, quotaKey, quotaHeld)
		metrics.SocialDependencyDegradedTotal.WithLabelValues("battle").Inc()
		if st, ok := status.FromError(err); ok {
			switch st.Code() {
			case codes.InvalidArgument, codes.FailedPrecondition, codes.NotFound, codes.PermissionDenied, codes.ResourceExhausted:
				return nil, st.Err()
			}
		}
		return nil, status.Error(codes.Unavailable, "battle service unavailable")
	}
	challenge := &model.BossChallenge{
		ID: challengeID64, BossID: bossID, PlayerID: playerID,
		ChallengeDate: date, BattleID: reply.GetBattleId(), CreatedAt: s.now(),
	}
	if err := s.repo.CreateBossChallenge(ctx, challenge); err != nil {
		// 战斗态已创建但挑战记录失败：不影响玩家尚可结算的事件幂等，只记录告警。
		s.logger.Warn("create boss challenge failed",
			zap.String("boss_id", bossID), zap.Int64("player_id", playerID), zap.Error(err))
	}
	return &socialv1.StartBossChallengeReply{
		BattleId: reply.GetBattleId(), Seed: reply.GetSeed(),
		ConfigVersion: reply.GetConfigVersion(), ConfigJson: reply.GetConfigJson(),
		EngineVersion: reply.GetEngineVersion(), BossId: bossID, ChallengeId: challengeID,
	}, nil
}

// releaseRedisQuota 在开局失败时归还已占用的 Redis 配额；失败只记日志。
func (s *Service) releaseRedisQuota(ctx context.Context, key string, held bool) {
	if !held || s.rdb == nil {
		return
	}
	if err := s.rdb.Decr(ctx, key).Err(); err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
	}
}

// HandleBattleSettled 消费 battle.settled 事件：仅 verified=true 且带 boss_id 的事件换算 Boss 伤害。
//
// 幂等链路：battle_id 唯一键保证事件重投不重复累计；Redis Lua 同步 HP 快照与排行，
// Redis 不可用时仅降级（DB 已保存 HP 快照，可供后续修复）。
func (s *Service) HandleBattleSettled(ctx context.Context, evt event.BattleSettled) error {
	if !evt.Verified || evt.BossID == "" || evt.PlayerID <= 0 || evt.BattleID == "" {
		return nil
	}
	boss, err := s.repo.GetBoss(ctx, evt.BossID)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		metrics.SocialBossDamageTotal.WithLabelValues("failed").Inc()
		s.logger.Warn("load boss for damage failed",
			zap.String("boss_id", evt.BossID), zap.String("battle_id", evt.BattleID), zap.Error(err))
		return err
	}
	if boss == nil || boss.Status != repo.BossStatusActive {
		metrics.SocialBossDamageTotal.WithLabelValues("ignored").Inc()
		return nil
	}
	if err := s.checkBossVisible(ctx, evt.PlayerID, boss); err != nil {
		metrics.SocialBossDamageTotal.WithLabelValues("rejected").Inc()
		return nil
	}
	damage := calculateBossDamage(boss, evt.Stars, evt.Killed, evt.Won)
	if damage <= 0 {
		metrics.SocialBossDamageTotal.WithLabelValues("zero").Inc()
		return nil
	}
	dmg := &model.BossDamage{
		BossID: evt.BossID, PlayerID: evt.PlayerID, BattleID: evt.BattleID,
		Damage: damage, Stars: evt.Stars, Killed: evt.Killed, CreatedAt: s.now(),
	}
	created, hp, bossStatus, err := s.repo.ApplyBossDamage(ctx, dmg)
	if err != nil {
		metrics.SocialBossDamageTotal.WithLabelValues("failed").Inc()
		s.logger.Error("apply boss damage failed",
			zap.String("boss_id", evt.BossID), zap.String("battle_id", evt.BattleID), zap.Error(err))
		return err
	}
	if !created {
		metrics.SocialBossDamageTotal.WithLabelValues("duplicate").Inc()
		return nil
	}
	metrics.SocialBossDamageTotal.WithLabelValues("ok").Inc()
	s.syncBossRedis(ctx, evt.BossID, evt.PlayerID, damage, hp)
	if bossStatus == repo.BossStatusActive && hp <= 0 {
		// 击杀后立即尝试结算；后台定时任务兜底重试，结算失败不影响主战斗结算响应。
		if _, err := s.settleBoss(ctx, evt.BossID); err != nil && status.Code(err) != codes.Aborted {
			metrics.SocialBossSettleTotal.WithLabelValues("failed").Inc()
			s.logger.Warn("auto settle boss failed",
				zap.String("boss_id", evt.BossID), zap.Error(err))
		}
	}
	return nil
}

// calculateBossDamage 按配置公式计算服务端认可伤害，防止客户端虚报。
func calculateBossDamage(boss *model.BossInstance, stars, killed int32, won bool) int64 {
	dmg := boss.DamageBase + int64(stars)*boss.DamagePerStar + int64(killed)*boss.DamagePerKill
	if won {
		dmg += boss.WinBonus
	}
	if dmg < 0 {
		dmg = 0
	}
	return dmg
}

// syncBossRedis 用 Lua 原子更新 Boss HP 快照与玩家伤害排行；Redis 异常仅打降级点。
func (s *Service) syncBossRedis(ctx context.Context, bossID string, playerID, damage, hp int64) {
	if s.rdb == nil {
		return
	}
	keys := []string{bossHPKeyPrefix + bossID, bossRankKeyPrefix + bossID}
	if err := bossUpdateScript.Run(ctx, s.rdb, keys, hp, damage, bossStateTTL, itoa(playerID)).Err(); err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
	}
}

// bossPB 将 Boss 模型转换为 proto，并尽量使用 Redis 当前 HP（只取更小值防止缓存偏大）。
func (s *Service) bossPB(ctx context.Context, b *model.BossInstance) *socialv1.BossInfo {
	hp := b.HP
	if s.rdb != nil {
		if raw, err := s.rdb.Get(ctx, bossHPKeyPrefix+b.BossID).Result(); err == nil {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 && v < hp {
				hp = v
			}
		}
	}
	return &socialv1.BossInfo{
		BossId: b.BossID, Scope: b.Scope, GuildId: b.GuildID, Name: b.Name,
		Level: b.Level, MaxHp: b.MaxHP, Hp: hp, StageId: b.StageID,
		DamageBase: b.DamageBase, DamagePerStar: b.DamagePerStar, DamagePerKill: b.DamagePerKill,
		WinBonus: b.WinBonus, MaxChallengesPerDay: b.MaxChallengesPerDay,
		StartAt: b.StartAt, EndAt: b.EndAt, Status: b.Status,
		ParticipationRewardJson: b.ParticipationRewardJSON, RankRewardsJson: b.RankRewardsJSON,
		LastHitRewardJson: b.LastHitRewardJSON, CreatedAt: b.CreatedAt.Unix(), SettledAt: b.SettledAt,
	}
}

// AdminCreateBoss 管理端创建 Boss 实例，校验参数与奖励配置并记录审计。
func (s *Service) AdminCreateBoss(ctx context.Context, req *socialv1.AdminCreateBossRequest) (*socialv1.BossInfo, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:write"); err != nil {
		return nil, err
	}
	scope := strings.ToLower(strings.TrimSpace(req.GetScope()))
	if scope != "world" && scope != "guild" {
		return nil, status.Error(codes.InvalidArgument, "scope must be world or guild")
	}
	if scope == "guild" && req.GetGuildId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "guild_id required for guild scope")
	}
	if scope == "world" && req.GetGuildId() != 0 {
		return nil, status.Error(codes.InvalidArgument, "guild_id must be 0 for world scope")
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" || len(name) > 128 {
		return nil, status.Error(codes.InvalidArgument, "boss name required and <=128 bytes")
	}
	if req.GetLevel() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "level must be positive")
	}
	if req.GetMaxHp() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "max_hp must be positive")
	}
	if req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id must be positive")
	}
	if req.GetDamageBase() < 0 || req.GetDamagePerStar() < 0 || req.GetDamagePerKill() < 0 || req.GetWinBonus() < 0 {
		return nil, status.Error(codes.InvalidArgument, "damage config must be non-negative")
	}
	if req.GetDamageBase() == 0 && req.GetDamagePerStar() == 0 && req.GetDamagePerKill() == 0 && req.GetWinBonus() == 0 {
		return nil, status.Error(codes.InvalidArgument, "damage formula must not be all zero")
	}
	if req.GetMaxChallengesPerDay() < 0 {
		return nil, status.Error(codes.InvalidArgument, "max_challenges_per_day must be non-negative")
	}
	nowUnix := s.now().Unix()
	if req.GetStartAt() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "start_at required")
	}
	if req.GetEndAt() <= req.GetStartAt() {
		return nil, status.Error(codes.InvalidArgument, "end_at must be after start_at")
	}
	if req.GetEndAt() <= nowUnix {
		return nil, status.Error(codes.InvalidArgument, "end_at must be in the future")
	}
	if scope == "guild" {
		guild, err := s.repo.GetGuild(ctx, req.GetGuildId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query guild failed", err)
		}
		if guild == nil {
			return nil, status.Error(codes.NotFound, "guild not found")
		}
	}
	if _, err := parseBossReward(req.GetParticipationRewardJson()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid participation_reward_json")
	}
	if _, err := parseRankRewards(req.GetRankRewardsJson()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid rank_rewards_json")
	}
	if _, err := parseBossReward(req.GetLastHitRewardJson()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid last_hit_reward_json")
	}
	bossID := "boss-" + strconv.FormatInt(s.ids.Next(), 10)
	now := s.now()
	boss := &model.BossInstance{
		BossID: bossID, Scope: scope, GuildID: req.GetGuildId(), Name: name,
		Level: req.GetLevel(), MaxHP: req.GetMaxHp(), HP: req.GetMaxHp(), StageID: req.GetStageId(),
		DamageBase: req.GetDamageBase(), DamagePerStar: req.GetDamagePerStar(),
		DamagePerKill: req.GetDamagePerKill(), WinBonus: req.GetWinBonus(),
		MaxChallengesPerDay: req.GetMaxChallengesPerDay(),
		StartAt:             req.GetStartAt(), EndAt: req.GetEndAt(), Status: repo.BossStatusActive,
		ParticipationRewardJSON: req.GetParticipationRewardJson(),
		RankRewardsJSON:         req.GetRankRewardsJson(),
		LastHitRewardJSON:       req.GetLastHitRewardJson(),
		CreatedByID:             req.GetOperatorId(), CreatedBy: req.GetOperator(),
		CreateReason: strings.TrimSpace(req.GetReason()), RequestID: req.GetRequestId(),
		CreatedAt: now, UpdatedAt: now,
	}
	var opErr error
	if err := s.repo.CreateBoss(ctx, boss); err != nil {
		opErr = errs.Internal(ctx, s.logger, "create boss failed", err)
	}
	if opErr == nil {
		s.syncBossRedis(ctx, bossID, 0, 0, boss.HP)
	}
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.boss.create", TargetType: "boss_instance", TargetID: 0, Operator: req.GetOperator(), OperatorID: req.GetOperatorId(), RequestID: req.GetRequestId(), Params: map[string]any{
		"boss_id": bossID, "scope": scope, "guild_id": req.GetGuildId(),
		"max_hp": req.GetMaxHp(), "stage_id": req.GetStageId(), "reason": req.GetReason(),
	}, Err: opErr})
	if opErr != nil {
		return nil, opErr
	}
	return s.bossPB(ctx, boss), nil
}

// AdminListBosses 管理端按状态查看 Boss 列表。
func (s *Service) AdminListBosses(ctx context.Context, req *socialv1.AdminListBossesRequest) (*socialv1.ListBossesReply, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:read"); err != nil {
		return nil, err
	}
	statusFilter := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	switch statusFilter {
	case "", repo.BossStatusActive, repo.BossStatusSettling, repo.BossStatusSettled, repo.BossStatusDisabled:
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid status")
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	rows, err := s.repo.ListBossesByStatus(ctx, statusFilter, limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListBossesReply{}, nil
	}
	out := make([]*socialv1.BossInfo, 0, len(rows))
	for i := range rows {
		out = append(out, s.bossPB(ctx, &rows[i]))
	}
	return &socialv1.ListBossesReply{Bosses: out}, nil
}

// AdminSettleBoss 管理端手动触发 Boss 结算；重复结算幂等返回当前状态。
func (s *Service) AdminSettleBoss(ctx context.Context, req *socialv1.AdminSettleBossRequest) (*socialv1.BossSettleReply, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:write"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.GetBossId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "boss_id required")
	}
	reply, err := s.settleBoss(ctx, req.GetBossId())
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.boss.settle", TargetType: "boss_instance", TargetID: 0, Operator: req.GetOperator(), OperatorID: req.GetOperatorId(), RequestID: req.GetRequestId(), Params: map[string]any{"boss_id": req.GetBossId(), "reason": req.GetReason()}, Err: err})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// settleBoss 执行 Boss 结算：分布式锁选主 → 标记 settling → 生成奖励占位 → 逐个幂等发奖 → settled。
//
// 奖励先写 boss_reward 唯一键再发放，调用 wallet/player/inventory 的 biz_id 幂等接口；
// 任一奖励发放失败保留 failed 状态由后台任务重试，已发奖励不会重复到账。
func (s *Service) settleBoss(ctx context.Context, bossID string) (*socialv1.BossSettleReply, error) {
	boss, err := s.repo.GetBoss(ctx, bossID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query boss failed", err)
	}
	if boss == nil {
		return nil, status.Error(codes.NotFound, "boss not found")
	}
	if boss.Status == repo.BossStatusSettled {
		metrics.SocialBossSettleTotal.WithLabelValues("duplicate").Inc()
		return &socialv1.BossSettleReply{Ok: true, Duplicate: true, BossId: bossID, Status: boss.Status}, nil
	}
	if boss.Status == repo.BossStatusDisabled {
		return nil, status.Error(codes.FailedPrecondition, "boss disabled")
	}
	// 仅 HP 归零或已过结束时间才允许自动/手动结算，避免管理端误点提前终结可挑战 Boss。
	nowUnix := s.now().Unix()
	if boss.HP > 0 && (boss.EndAt <= 0 || nowUnix < boss.EndAt) {
		return nil, status.Error(codes.FailedPrecondition, "boss still active")
	}
	var release func()
	if s.rdb != nil {
		rel, ok, err := lock.Acquire(ctx, s.rdb, "lock:social:boss_settle:"+bossID, 30*time.Second)
		if err != nil {
			return nil, status.Error(codes.Unavailable, "acquire boss settle lock failed")
		}
		if !ok {
			metrics.SocialBossSettleTotal.WithLabelValues("locked").Inc()
			return nil, status.Error(codes.Aborted, "boss settlement in progress")
		}
		release = rel
		defer release()
	}
	// 锁内重读，避免并发结算基于过期状态重复发奖。
	boss, err = s.repo.GetBoss(ctx, bossID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "reload boss failed", err)
	}
	if boss == nil {
		return nil, status.Error(codes.NotFound, "boss not found")
	}
	if boss.Status == repo.BossStatusSettled {
		metrics.SocialBossSettleTotal.WithLabelValues("duplicate").Inc()
		return &socialv1.BossSettleReply{Ok: true, Duplicate: true, BossId: bossID, Status: boss.Status}, nil
	}
	marked, err := s.repo.MarkBossSettling(ctx, bossID, s.now().Add(-60*time.Second))
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "mark boss settling failed", err)
	}
	if !marked {
		// 其他实例刚完成结算或正在结算，返回当前最新状态。
		if cur, e := s.repo.GetBoss(ctx, bossID); e == nil && cur != nil && cur.Status == repo.BossStatusSettled {
			metrics.SocialBossSettleTotal.WithLabelValues("duplicate").Inc()
			return &socialv1.BossSettleReply{Ok: true, Duplicate: true, BossId: bossID, Status: cur.Status}, nil
		}
		return nil, status.Error(codes.Aborted, "boss settlement in progress")
	}
	damages, err := s.repo.ListBossDamageByBoss(ctx, bossID)
	if err != nil {
		_ = s.repo.RevertBossToActive(ctx, bossID)
		return nil, errs.Internal(ctx, s.logger, "list boss damage failed", err)
	}
	rank, err := s.repo.ListBossDamageRank(ctx, bossID, s.cfg.BossRankSize)
	if err != nil {
		_ = s.repo.RevertBossToActive(ctx, bossID)
		return nil, errs.Internal(ctx, s.logger, "list boss rank failed", err)
	}
	var totalDamage int64
	participants := make(map[int64]bool, len(damages))
	for _, d := range damages {
		totalDamage += d.Damage
		participants[d.PlayerID] = true
	}
	// 最后一击仅在 Boss 被击杀（HP<=0）时认定，超时结算不发放最后一击奖。
	lastHitPlayer := int64(0)
	if boss.HP <= 0 && len(damages) > 0 {
		lastHitPlayer = damages[len(damages)-1].PlayerID
	}
	createdRewards := make([]*model.BossReward, 0)
	participationReward, err := parseBossReward(boss.ParticipationRewardJSON)
	if err != nil {
		_ = s.repo.RevertBossToActive(ctx, bossID)
		return nil, errs.Internal(ctx, s.logger, "invalid participation reward config", err)
	}
	if !participationReward.isEmpty() {
		ids := make([]int64, 0, len(participants))
		for pid := range participants {
			ids = append(ids, pid)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, pid := range ids {
			row, created, err := s.ensureBossReward(ctx, bossID, pid, "participation",
				fmt.Sprintf("boss:%s:participation:%d", bossID, pid), participationReward)
			if err != nil {
				_ = s.repo.RevertBossToActive(ctx, bossID)
				return nil, errs.Internal(ctx, s.logger, "create participation reward failed", err)
			}
			if created {
				createdRewards = append(createdRewards, row)
			}
		}
	}
	rankRewards, err := parseRankRewards(boss.RankRewardsJSON)
	if err != nil {
		_ = s.repo.RevertBossToActive(ctx, bossID)
		return nil, errs.Internal(ctx, s.logger, "invalid rank reward config", err)
	}
	for i, entry := range rank {
		rw, ok := rankRewardFor(rankRewards, i+1)
		if !ok {
			continue
		}
		row, created, err := s.ensureBossReward(ctx, bossID, entry.PlayerID, "rank",
			fmt.Sprintf("boss:%s:rank:%d:%d", bossID, i+1, entry.PlayerID), rw)
		if err != nil {
			_ = s.repo.RevertBossToActive(ctx, bossID)
			return nil, errs.Internal(ctx, s.logger, "create rank reward failed", err)
		}
		if created {
			createdRewards = append(createdRewards, row)
		}
	}
	lastHitReward, err := parseBossReward(boss.LastHitRewardJSON)
	if err == nil && lastHitPlayer > 0 && !lastHitReward.isEmpty() {
		row, created, err := s.ensureBossReward(ctx, bossID, lastHitPlayer, "last_hit",
			fmt.Sprintf("boss:%s:last_hit:%d", bossID, lastHitPlayer), lastHitReward)
		if err != nil {
			_ = s.repo.RevertBossToActive(ctx, bossID)
			return nil, errs.Internal(ctx, s.logger, "create last hit reward failed", err)
		}
		if created {
			createdRewards = append(createdRewards, row)
		}
	}
	rewardOK := 0
	for _, row := range createdRewards {
		if err := s.grantBossReward(ctx, row); err != nil {
			metrics.SocialBossRewardTotal.WithLabelValues("failed").Inc()
			s.logger.Warn("grant boss reward failed, will retry",
				zap.String("boss_id", bossID), zap.Int64("player_id", row.PlayerID),
				zap.String("biz_id", row.BizID), zap.Error(err))
			continue
		}
		rewardOK++
		metrics.SocialBossRewardTotal.WithLabelValues("ok").Inc()
	}
	// 发奖失败不阻塞标记 settled：奖励记录已落库为 failed/pending，由后台重试任务补齐。
	if err := s.repo.MarkBossSettled(ctx, bossID, nowUnix); err != nil {
		_ = s.repo.RevertBossToActive(ctx, bossID)
		return nil, errs.Internal(ctx, s.logger, "mark boss settled failed", err)
	}
	metrics.SocialBossSettleTotal.WithLabelValues("ok").Inc()
	return &socialv1.BossSettleReply{
		Ok: true, Duplicate: false, BossId: bossID, Status: repo.BossStatusSettled,
		TotalDamage: totalDamage, RewardCount: int32(len(createdRewards)),
	}, nil
}

// ensureBossReward 创建幂等奖励记录；已存在时返回 created=false 不重复发奖。
func (s *Service) ensureBossReward(ctx context.Context, bossID string, playerID int64, rewardType, bizID string, rw bossReward) (*model.BossReward, bool, error) {
	raw, err := json.Marshal(rw)
	if err != nil {
		return nil, false, err
	}
	row := &model.BossReward{
		BossID: bossID, PlayerID: playerID, RewardType: rewardType,
		BizID: bizID, RewardJSON: string(raw), Status: repo.BossRewardPending, CreatedAt: s.now(),
	}
	created, err := s.repo.CreateBossReward(ctx, row)
	if err != nil {
		return nil, false, err
	}
	if !created {
		existing, err := s.repo.GetBossRewardByBizID(ctx, bizID)
		if err != nil {
			return nil, false, err
		}
		if existing == nil {
			return nil, false, errors.New("boss reward conflict without existing row")
		}
		return existing, false, nil
	}
	return row, true, nil
}

// grantBossReward 按奖励记录幂等发放奖励；全部子项使用各自 biz_id 后缀写入下游幂等键。
func (s *Service) grantBossReward(ctx context.Context, row *model.BossReward) error {
	if row.Status == repo.BossRewardCompleted {
		return nil
	}
	rw, err := parseBossReward(row.RewardJSON)
	if err != nil {
		_ = s.repo.UpdateBossRewardStatus(ctx, row.BizID, repo.BossRewardFailed)
		return err
	}
	if rw.isEmpty() {
		return s.repo.UpdateBossRewardStatus(ctx, row.BizID, repo.BossRewardCompleted)
	}
	if rw.Gold > 0 || rw.Diamond > 0 || rw.Stamina > 0 {
		if s.wallet == nil {
			return errors.New("wallet client unavailable")
		}
		for _, cur := range []struct {
			currency string
			amount   int64
		}{
			{"gold", rw.Gold}, {"diamond", rw.Diamond}, {"stamina", rw.Stamina},
		} {
			if cur.amount <= 0 {
				continue
			}
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: row.PlayerID, Amount: cur.amount, BizType: "boss_reward",
				BizId: row.BizID + ":" + cur.currency, Currency: cur.currency,
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit %s: %w", cur.currency, err)
			}
		}
	}
	if rw.Exp > 0 {
		if s.player == nil {
			return errors.New("player client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: row.PlayerID, Exp: rw.Exp, BizId: row.BizID + ":exp",
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant exp: %w", err)
		}
	}
	for _, it := range rw.Items {
		if s.inventory == nil {
			return errors.New("inventory client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: row.PlayerID, ItemId: it.ItemID, Count: it.Count,
			BizId: fmt.Sprintf("%s:item:%d", row.BizID, it.ItemID),
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	return s.repo.UpdateBossRewardStatus(ctx, row.BizID, repo.BossRewardCompleted)
}

// RunBossSettlementOnce 执行一轮后台维护：到期/零血 Boss 结算、失败奖励重试、过期聊天清理。
// 由 cmd/social 定时调用；每个子任务独立容错，避免单点失败影响其余维护。
func (s *Service) RunBossSettlementOnce(ctx context.Context) {
	nowUnix := s.now().Unix()
	candidates, err := s.repo.ListBossSettleCandidates(ctx, nowUnix, 20)
	if err != nil {
		metrics.SocialBossSettleTotal.WithLabelValues("failed").Inc()
		s.logger.Warn("list boss settle candidates failed", zap.Error(err))
	} else {
		for _, b := range candidates {
			if _, err := s.settleBoss(ctx, b.BossID); err != nil {
				if status.Code(err) != codes.Aborted && status.Code(err) != codes.FailedPrecondition {
					metrics.SocialBossSettleTotal.WithLabelValues("failed").Inc()
					s.logger.Warn("settle boss candidate failed",
						zap.String("boss_id", b.BossID), zap.Error(err))
				}
			}
		}
	}
	pending, err := s.repo.ListPendingBossRewards(ctx, 100)
	if err != nil {
		s.logger.Warn("list pending boss rewards failed", zap.Error(err))
	} else {
		for i := range pending {
			row := &pending[i]
			// 结算时新创建的奖励可能刚刚发出，重试仍以各自 biz_id 幂等保障。
			if err := s.grantBossReward(ctx, row); err != nil {
				metrics.SocialBossRewardTotal.WithLabelValues("failed").Inc()
				continue
			}
			metrics.SocialBossRewardTotal.WithLabelValues("ok").Inc()
		}
	}
	retention := s.now().AddDate(0, 0, -s.cfg.ChatRetentionDays)
	if n, err := s.repo.DeleteChatMessagesBefore(ctx, retention, 500); err != nil {
		s.logger.Warn("cleanup chat messages failed", zap.Error(err))
	} else if n > 0 {
		s.logger.Info("cleaned up expired chat messages", zap.Int64("rows", n))
	}
}
