package service

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
)

// ResolveAssist 解析助战请求：校验玩法配置、好友/公会关系、关卡与塔白名单，
// 按配置截断借用塔等级，并原子占用一次每日助战次数。
//
// 返回 allowed=false 表示业务规则拒绝（非依赖异常），reason 供 battle 透传错误；
// 依赖（config/inventory/mysql）异常返回 gRPC Unavailable/Internal，由 battle 按无加成降级。
func (s *Service) ResolveAssist(ctx context.Context, req *socialv1.ResolveAssistRequest) (*socialv1.ResolveAssistReply, error) {
	playerID := req.GetPlayerId()
	ownerID := req.GetOwnerPlayerId()
	if playerID <= 0 || ownerID <= 0 || req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id, owner_player_id and stage_id required")
	}
	if playerID == ownerID {
		metrics.SocialAssistResolveTotal.WithLabelValues("rejected").Inc()
		return &socialv1.ResolveAssistReply{Allowed: false, Reason: "cannot assist yourself"}, nil
	}
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	cfg, err := s.configCli.GetAssistConfig(callCtx, &configv1.GetAssistConfigRequest{})
	cancel()
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("config").Inc()
		return nil, status.Error(codes.Unavailable, "load assist config failed")
	}
	if !cfg.GetEnabled() {
		metrics.SocialAssistResolveTotal.WithLabelValues("disabled").Inc()
		return &socialv1.ResolveAssistReply{Allowed: false, Reason: "assist disabled"}, nil
	}
	if len(cfg.GetAllowedStageIds()) > 0 && !containsInt32(cfg.GetAllowedStageIds(), req.GetStageId()) {
		metrics.SocialAssistResolveTotal.WithLabelValues("rejected").Inc()
		return &socialv1.ResolveAssistReply{Allowed: false, Reason: "stage not allowed for assist"}, nil
	}
	source, err := s.assistRelation(ctx, playerID, ownerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query assist relation failed", err)
	}
	if source == "" {
		metrics.SocialAssistResolveTotal.WithLabelValues("rejected").Inc()
		return &socialv1.ResolveAssistReply{Allowed: false, Reason: "not friend or guild member"}, nil
	}
	// 目标玩家必须存在，避免借用已注销/不存在的账号塔等级。
	if s.player != nil {
		if _, err := s.playerProfile(ctx, ownerID); err != nil {
			if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
				metrics.SocialAssistResolveTotal.WithLabelValues("rejected").Inc()
				return &socialv1.ResolveAssistReply{Allowed: false, Reason: "owner not found"}, nil
			}
			return nil, status.Error(codes.Unavailable, "player service unavailable")
		}
	}
	if s.inventory == nil {
		return nil, status.Error(codes.Unavailable, "inventory service unavailable")
	}
	invCtx, invCancel := context.WithTimeout(ctx, 2*time.Second)
	towers, err := s.inventory.GetTowers(invCtx, &inventoryv1.GetTowersRequest{PlayerId: ownerID})
	invCancel()
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("inventory").Inc()
		return nil, status.Error(codes.Unavailable, "inventory service unavailable")
	}
	allowedTowers := make(map[int32]bool, len(cfg.GetAllowedTowerIds()))
	for _, id := range cfg.GetAllowedTowerIds() {
		allowedTowers[id] = true
	}
	maxLevel := cfg.GetMaxTowerLevel()
	levels := make(map[int32]int32, len(towers.GetTowers()))
	for _, t := range towers.GetTowers() {
		if t.GetTowerId() <= 0 || t.GetLevel() <= 0 {
			continue
		}
		if len(allowedTowers) > 0 && !allowedTowers[t.GetTowerId()] {
			continue
		}
		lv := t.GetLevel()
		// 助战借用等级受配置上限截断，防止高等级好友塔破坏关卡难度曲线。
		if maxLevel > 0 && lv > maxLevel {
			lv = maxLevel
		}
		levels[t.GetTowerId()] = lv
	}
	if len(levels) == 0 {
		metrics.SocialAssistResolveTotal.WithLabelValues("rejected").Inc()
		return &socialv1.ResolveAssistReply{Allowed: false, Reason: "no assist towers available"}, nil
	}
	limit := cfg.GetDailyLimit()
	if limit <= 0 {
		limit = int32(s.cfg.AssistDefaultDailyLimit)
	}
	date := s.today()
	ok, used, err := s.repo.TryConsumeAssistUsage(ctx, playerID, date, limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return nil, errs.Internal(ctx, s.logger, "consume assist usage failed", err)
	}
	if !ok || used > limit {
		metrics.SocialAssistResolveTotal.WithLabelValues("limit").Inc()
		return &socialv1.ResolveAssistReply{
			Allowed: false, Reason: "daily assist limit reached", OwnerPlayerId: ownerID,
		}, nil
	}
	metrics.SocialAssistResolveTotal.WithLabelValues("ok").Inc()
	return &socialv1.ResolveAssistReply{
		Allowed: true, OwnerPlayerId: ownerID, Source: source, TowerLevels: levels,
	}, nil
}

// assistRelation 判断借用者与塔主人关系，返回 friend / guild / 空。
func (s *Service) assistRelation(ctx context.Context, playerID, ownerID int64) (string, error) {
	ok, err := s.repo.AreFriends(ctx, playerID, ownerID)
	if err != nil {
		return "", err
	}
	if ok {
		return "friend", nil
	}
	a, err := s.repo.GetGuildMember(ctx, playerID)
	if err != nil {
		return "", err
	}
	if a == nil {
		return "", nil
	}
	b, err := s.repo.GetGuildMember(ctx, ownerID)
	if err != nil {
		return "", err
	}
	if b != nil && a.GuildID == b.GuildID {
		return "guild", nil
	}
	return "", nil
}

// ReleaseAssistUsage 在战斗开局失败时归还当日助战次数；失败只记降级指标。
func (s *Service) ReleaseAssistUsage(ctx context.Context, playerID int64) {
	if err := s.repo.DecrementAssistUsage(ctx, playerID, s.today()); err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
	}
}

// containsInt32 判断切片是否包含目标值，用于配置白名单匹配。
func containsInt32(list []int32, target int32) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}
