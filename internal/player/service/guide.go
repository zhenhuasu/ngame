// Package service 实现新手引导步骤查询与顺序推进。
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
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// GetGuide 返回玩家当前引导步骤与配置步骤列表。
func (s *Service) GetGuide(ctx context.Context, req *playerv1.GetGuideRequest) (*playerv1.GetGuideReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	steps, err := s.loadGuideSteps(ctx)
	if err != nil {
		return nil, err
	}
	current := int32(0)
	if row, err := s.repo.GetGuide(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guide failed", err)
	} else if row != nil {
		current = row.Step
	}
	out := make([]*playerv1.GuideStep, 0, len(steps))
	completed := true
	for _, st := range steps {
		if !st.GetEnabled() {
			continue
		}
		completed = false
		out = append(out, &playerv1.GuideStep{
			Step:        st.GetStep(),
			Title:       st.GetTitle(),
			Description: st.GetDescription(),
			RewardJson:  st.GetRewardJson(),
			Completed:   st.GetStep() <= current,
		})
	}
	if len(out) > 0 {
		completed = current >= out[len(out)-1].Step
	}
	return &playerv1.GetGuideReply{CurrentStep: current, Steps: out, Completed: completed}, nil
}

// AdvanceGuide 顺序推进到下一步；step 缺省为当前步骤+1，也允许客户端显式传目标步骤用于幂等重试。
// 仅允许 +1 推进，不能跳步；奖励先以 guide:{step} 幂等发放再更新步骤，失败可安全重试。
func (s *Service) AdvanceGuide(ctx context.Context, req *playerv1.AdvanceGuideRequest) (*playerv1.AdvanceGuideReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	steps, err := s.loadGuideSteps(ctx)
	if err != nil {
		return nil, err
	}
	current := int32(0)
	if row, err := s.repo.GetGuide(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guide failed", err)
	} else if row != nil {
		current = row.Step
	}
	target := req.GetStep()
	if target <= 0 {
		target = current + 1
	}
	if target <= current {
		metrics.GuideAdvanceTotal.WithLabelValues("duplicate").Inc()
		return &playerv1.AdvanceGuideReply{Ok: true, Step: current, Duplicate: true}, nil
	}
	if target != current+1 {
		metrics.GuideAdvanceTotal.WithLabelValues("rejected").Inc()
		return &playerv1.AdvanceGuideReply{Ok: false, Reason: "step out of order", Step: current}, nil
	}
	var stepCfg *configv1.GuideStepInfo
	var maxStep int32
	for _, st := range steps {
		if !st.GetEnabled() {
			continue
		}
		if st.GetStep() > maxStep {
			maxStep = st.GetStep()
		}
		if st.GetStep() == target {
			stepCfg = st
		}
	}
	if stepCfg == nil {
		// 已完成全部启用步骤后的再次推进视为幂等成功，避免客户端重试拿到报错。
		if maxStep > 0 && current >= maxStep {
			metrics.GuideAdvanceTotal.WithLabelValues("duplicate").Inc()
			return &playerv1.AdvanceGuideReply{Ok: true, Step: current, Duplicate: true}, nil
		}
		metrics.GuideAdvanceTotal.WithLabelValues("rejected").Inc()
		return &playerv1.AdvanceGuideReply{Ok: false, Reason: "invalid guide step", Step: current}, nil
	}
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "ensure player failed", err)
	}
	rw, err := reward.Parse(stepCfg.GetRewardJson())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "invalid guide config", err)
	}
	bizID := fmt.Sprintf("guide:%d", target)
	if err := s.grantReward(ctx, playerID, "guide_reward", bizID, rw); err != nil {
		s.logger.Error("grant guide reward",
			zap.Int64("player_id", playerID), zap.Int32("step", target), zap.Error(err))
		metrics.GuideAdvanceTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant guide reward failed")
	}
	if err := s.repo.CreateGuideIfAbsent(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "init guide failed", err)
	}
	updated, err := s.repo.UpdateGuideStep(ctx, playerID, current, target)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "update guide failed", err)
	}
	if !updated {
		row, err := s.repo.GetGuide(ctx, playerID)
		if err != nil || row == nil {
			if err == nil {
				err = fmt.Errorf("guide missing after update: player_id=%d step=%d", playerID, target)
			}
			return nil, errs.Internal(ctx, s.logger, "reload guide failed", err)
		}
		if row.Step >= target {
			metrics.GuideAdvanceTotal.WithLabelValues("duplicate").Inc()
			return &playerv1.AdvanceGuideReply{Ok: true, Step: row.Step, Duplicate: true}, nil
		}
		metrics.GuideAdvanceTotal.WithLabelValues("rejected").Inc()
		return &playerv1.AdvanceGuideReply{Ok: false, Reason: "guide state changed", Step: row.Step}, nil
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	metrics.GuideAdvanceTotal.WithLabelValues("ok").Inc()
	return &playerv1.AdvanceGuideReply{
		Ok:      true,
		Step:    target,
		Gold:    rw.Gold,
		Diamond: rw.Diamond,
		Exp:     rw.Exp,
		Items:   toItemRewards(rw.Items),
	}, nil
}
