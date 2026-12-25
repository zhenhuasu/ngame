// Package service 实现一次性成就的查询与幂等领奖。
package service

import (
	"context"
	"fmt"
	"strconv"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// GetAchievements 返回启用成就及一次性进度。
func (s *Service) GetAchievements(ctx context.Context, req *playerv1.GetAchievementsRequest) (*playerv1.GetAchievementsReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	achievements, err := s.loadAchievements(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ListQuestProgress(ctx, playerID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query achievement progress failed")
	}
	progress := make(map[int32]int32, len(rows))
	claimed := make(map[int32]bool, len(rows))
	for _, row := range rows {
		if row.PeriodKey != "once" {
			continue
		}
		progress[row.QuestID] = row.Progress
		if row.Claimed {
			claimed[row.QuestID] = true
		}
	}
	out := make([]*playerv1.AchievementInfo, 0, len(achievements))
	for _, a := range achievements {
		if !a.GetEnabled() {
			continue
		}
		target := a.GetTarget()
		if target <= 0 {
			target = 1
		}
		cur := progress[a.GetAchievementId()]
		if cur > target {
			cur = target
		}
		isClaimed := claimed[a.GetAchievementId()]
		out = append(out, &playerv1.AchievementInfo{
			AchievementId: a.GetAchievementId(),
			Name:          a.GetName(),
			Description:   a.GetDescription(),
			Type:          a.GetType(),
			Target:        target,
			Progress:      cur,
			Claimed:       isClaimed,
			Claimable:     cur >= target && !isClaimed,
			RewardJson:    a.GetRewardJson(),
			Jump:          a.GetJump(),
			SortOrder:     a.GetSortOrder(),
		})
	}
	return &playerv1.GetAchievementsReply{Achievements: out}, nil
}

// ClaimAchievement 领取已达成成就奖励；固定 biz_id=achievement:{id} 保证幂等。
func (s *Service) ClaimAchievement(ctx context.Context, req *playerv1.ClaimAchievementRequest) (*playerv1.ClaimRewardReply, error) {
	playerID, achievementID := req.GetPlayerId(), req.GetAchievementId()
	if playerID <= 0 || achievementID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and achievement_id required")
	}
	achievements, err := s.loadAchievements(ctx)
	if err != nil {
		return nil, err
	}
	var achievement *configv1.AchievementConfigInfo
	for _, a := range achievements {
		if a.GetAchievementId() == achievementID && a.GetEnabled() {
			achievement = a
			break
		}
	}
	if achievement == nil {
		return nil, status.Error(codes.NotFound, "achievement not found")
	}
	target := achievement.GetTarget()
	if target <= 0 {
		target = 1
	}
	prog, err := s.repo.GetQuestProgress(ctx, playerID, achievementID, "once")
	if err != nil {
		return nil, status.Error(codes.Internal, "query achievement progress failed")
	}
	if prog == nil || prog.Progress < target {
		metrics.AchievementClaimTotal.WithLabelValues("rejected").Inc()
		return &playerv1.ClaimRewardReply{Ok: false, Reason: "achievement not completed"}, nil
	}
	rw, err := reward.Parse(achievement.GetRewardJson())
	if err != nil {
		s.logger.Error("invalid achievement reward config", zap.Int32("achievement_id", achievementID), zap.Error(err))
		return nil, status.Error(codes.Internal, "invalid achievement config")
	}
	// 领奖前确保玩家资料存在，否则经验流水写入成功但玩家金币行缺失会导致发奖丢失。
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}
	bizID := fmt.Sprintf("achievement:%d", achievementID)
	if err := s.grantReward(ctx, playerID, "achievement_reward", bizID, rw); err != nil {
		s.logger.Error("grant achievement reward",
			zap.Int64("player_id", playerID), zap.Int32("achievement_id", achievementID), zap.Error(err))
		metrics.AchievementClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant achievement reward failed")
	}
	already, err := s.repo.MarkClaimed(ctx, playerID, achievementID, "once")
	if err != nil {
		return nil, status.Error(codes.Internal, "mark achievement claimed failed")
	}
	duplicate := prog.Claimed || already
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	if duplicate {
		metrics.AchievementClaimTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.AchievementClaimTotal.WithLabelValues("ok").Inc()
	}
	return &playerv1.ClaimRewardReply{
		Ok:        true,
		Gold:      rw.Gold,
		Diamond:   rw.Diamond,
		Exp:       rw.Exp,
		Items:     toItemRewards(rw.Items),
		Duplicate: duplicate,
	}, nil
}
