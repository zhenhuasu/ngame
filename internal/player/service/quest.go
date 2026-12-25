// Package service 实现日常/周常任务的查询与幂等领奖。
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

// questProgressKey 构造内存映射键，区分配置 ID 与周期。
func questProgressKey(questID int32, periodKey string) string {
	return fmt.Sprintf("%d|%s", questID, periodKey)
}

// GetQuests 返回当前生效任务及本周期进度，周期键由服务端时间计算。
func (s *Service) GetQuests(ctx context.Context, req *playerv1.GetQuestsRequest) (*playerv1.GetQuestsReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	quests, err := s.loadQuests(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ListQuestProgress(ctx, playerID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query quest progress failed")
	}
	byKey := make(map[string]int, len(rows))
	for _, row := range rows {
		byKey[questProgressKey(row.QuestID, row.PeriodKey)] = int(row.Progress)
	}
	claimed := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Claimed {
			claimed[questProgressKey(row.QuestID, row.PeriodKey)] = true
		}
	}
	now := s.nowTime().In(s.retentionLocation(ctx))
	out := make([]*playerv1.QuestInfo, 0, len(quests))
	for _, q := range quests {
		if !q.GetEnabled() {
			continue
		}
		target := q.GetTarget()
		if target <= 0 {
			target = 1
		}
		pk := periodKey(q.GetPeriod(), now)
		key := questProgressKey(q.GetQuestId(), pk)
		progress := int32(byKey[key])
		if progress > target {
			progress = target
		}
		isClaimed := claimed[key]
		out = append(out, &playerv1.QuestInfo{
			QuestId:     q.GetQuestId(),
			Name:        q.GetName(),
			Description: q.GetDescription(),
			Type:        q.GetType(),
			Target:      target,
			Progress:    progress,
			Period:      q.GetPeriod(),
			PeriodKey:   pk,
			Claimed:     isClaimed,
			Claimable:   progress >= target && !isClaimed,
			RewardJson:  q.GetRewardJson(),
			Jump:        q.GetJump(),
			SortOrder:   q.GetSortOrder(),
		})
	}
	return &playerv1.GetQuestsReply{Quests: out}, nil
}

// ClaimQuest 领取已达成任务奖励。领奖前不依赖 claimed 短路，
// 每次都用固定 biz_id 幂等重放，确保上次发放中断后玩家重试可以补齐。
func (s *Service) ClaimQuest(ctx context.Context, req *playerv1.ClaimQuestRequest) (*playerv1.ClaimRewardReply, error) {
	playerID, questID := req.GetPlayerId(), req.GetQuestId()
	if playerID <= 0 || questID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and quest_id required")
	}
	quests, err := s.loadQuests(ctx)
	if err != nil {
		return nil, err
	}
	var quest *configv1.QuestConfigInfo
	for _, q := range quests {
		if q.GetQuestId() == questID && q.GetEnabled() {
			quest = q
			break
		}
	}
	if quest == nil {
		return nil, status.Error(codes.NotFound, "quest not found")
	}
	target := quest.GetTarget()
	if target <= 0 {
		target = 1
	}
	now := s.nowTime().In(s.retentionLocation(ctx))
	pk := periodKey(quest.GetPeriod(), now)
	prog, err := s.repo.GetQuestProgress(ctx, playerID, questID, pk)
	if err != nil {
		return nil, status.Error(codes.Internal, "query quest progress failed")
	}
	if prog == nil || prog.Progress < target {
		metrics.QuestClaimTotal.WithLabelValues("rejected").Inc()
		return &playerv1.ClaimRewardReply{Ok: false, Reason: "quest not completed"}, nil
	}
	rw, err := reward.Parse(quest.GetRewardJson())
	if err != nil {
		s.logger.Error("invalid quest reward config", zap.Int32("quest_id", questID), zap.Error(err))
		return nil, status.Error(codes.Internal, "invalid quest config")
	}
	// 领奖前确保玩家资料存在，否则经验流水写入成功但玩家金币行缺失会导致发奖丢失。
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}
	bizID := fmt.Sprintf("quest:%d:%s", questID, pk)
	if err := s.grantReward(ctx, playerID, "quest_reward", bizID, rw); err != nil {
		s.logger.Error("grant quest reward",
			zap.Int64("player_id", playerID), zap.Int32("quest_id", questID), zap.Error(err))
		metrics.QuestClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant quest reward failed")
	}
	already, err := s.repo.MarkClaimed(ctx, playerID, questID, pk)
	if err != nil {
		return nil, status.Error(codes.Internal, "mark quest claimed failed")
	}
	duplicate := prog.Claimed || already
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	if duplicate {
		metrics.QuestClaimTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.QuestClaimTotal.WithLabelValues("ok").Inc()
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
