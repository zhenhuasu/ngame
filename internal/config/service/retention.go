// Package service 提供签到、任务、成就与新手引导配置的只读下发接口。
package service

import (
	"context"
	"fmt"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/model"
)

// loadRetentionUnlocked 装载留存类配置。调用方必须已持有 s.mu 写锁。
//
// 任务与成就共用 player_quest_progress 表，这里强制校验 ID 全局唯一，
// 防止启动后出现两个业务写同一进度行导致进度串线。
// validateRetentionConfig 在写入缓存前校验任务与成就 ID 不冲突。
//
// 校验必须发生在替换内存缓存之前：否则 KeepOldCache 语义被破坏，
// 一个损坏的库会让正在服务的实例先清掉可用配置再报错。
func validateRetentionConfig(quests []model.QuestConfig, achievements []model.AchievementConfig) error {
	seen := make(map[int32]string, len(quests)+len(achievements))
	for _, q := range quests {
		if prev, ok := seen[q.QuestID]; ok {
			return fmt.Errorf("quest id %d conflicts with %s", q.QuestID, prev)
		}
		seen[q.QuestID] = "quest"
	}
	for _, a := range achievements {
		if prev, ok := seen[a.AchievementID]; ok {
			return fmt.Errorf("achievement id %d conflicts with %s", a.AchievementID, prev)
		}
		seen[a.AchievementID] = "achievement"
	}
	return nil
}

// loadRetentionUnlocked 在调用方已持有写锁时将留存配置写入内存缓存。
func (s *Service) loadRetentionUnlocked(
	signin *model.SigninConfig,
	quests []model.QuestConfig,
	achievements []model.AchievementConfig,
	guides []model.GuideConfig,
) error {
	seen := make(map[int32]string, len(quests)+len(achievements))
	if signin != nil {
		s.signinCfg = &configv1.SigninConfigInfo{
			CycleDays:         signin.CycleDays,
			DailyRewardsJson:  signin.DailyRewardsJSON,
			StreakRewardsJson: signin.StreakRewardsJSON,
			Timezone:          signin.Timezone,
			Enabled:           signin.Enabled,
		}
	} else {
		s.signinCfg = &configv1.SigninConfigInfo{}
	}
	s.quests = make([]*configv1.QuestConfigInfo, 0, len(quests))
	for _, q := range quests {
		if prev, ok := seen[q.QuestID]; ok {
			return fmt.Errorf("quest id %d conflicts with %s", q.QuestID, prev)
		}
		seen[q.QuestID] = "quest"
		s.quests = append(s.quests, &configv1.QuestConfigInfo{
			QuestId:     q.QuestID,
			Name:        q.Name,
			Description: q.Description,
			Type:        q.Type,
			Target:      q.Target,
			Period:      q.Period,
			RewardJson:  q.RewardJSON,
			Jump:        q.Jump,
			SortOrder:   q.SortOrder,
			Enabled:     q.Enabled,
		})
	}
	s.achievements = make([]*configv1.AchievementConfigInfo, 0, len(achievements))
	for _, a := range achievements {
		if prev, ok := seen[a.AchievementID]; ok {
			return fmt.Errorf("achievement id %d conflicts with %s", a.AchievementID, prev)
		}
		seen[a.AchievementID] = "achievement"
		s.achievements = append(s.achievements, &configv1.AchievementConfigInfo{
			AchievementId: a.AchievementID,
			Name:          a.Name,
			Description:   a.Description,
			Type:          a.Type,
			Target:        a.Target,
			RewardJson:    a.RewardJSON,
			Jump:          a.Jump,
			SortOrder:     a.SortOrder,
			Enabled:       a.Enabled,
		})
	}
	s.guideSteps = make([]*configv1.GuideStepInfo, 0, len(guides))
	for _, g := range guides {
		s.guideSteps = append(s.guideSteps, &configv1.GuideStepInfo{
			Step:        g.Step,
			Title:       g.Title,
			Description: g.Description,
			RewardJson:  g.RewardJSON,
			Enabled:     g.Enabled,
		})
	}
	return nil
}

// GetSigninConfig 返回签到配置快照；未配置时返回禁用配置。
func (s *Service) GetSigninConfig(_ context.Context, _ *configv1.GetSigninConfigRequest) (*configv1.SigninConfigInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.signinCfg == nil {
		return &configv1.SigninConfigInfo{}, nil
	}
	return s.signinCfg, nil
}

// ListQuests 返回任务配置列表（只读共享，调用方不得修改返回对象）。
func (s *Service) ListQuests(_ context.Context, _ *configv1.ListQuestsRequest) (*configv1.ListQuestsReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.QuestConfigInfo, len(s.quests))
	copy(out, s.quests)
	return &configv1.ListQuestsReply{Quests: out}, nil
}

// ListAchievements 返回成就配置列表（只读共享，调用方不得修改返回对象）。
func (s *Service) ListAchievements(_ context.Context, _ *configv1.ListAchievementsRequest) (*configv1.ListAchievementsReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.AchievementConfigInfo, len(s.achievements))
	copy(out, s.achievements)
	return &configv1.ListAchievementsReply{Achievements: out}, nil
}

// GetGuideConfig 返回按步骤排序的新手引导配置。
func (s *Service) GetGuideConfig(_ context.Context, _ *configv1.GetGuideConfigRequest) (*configv1.GetGuideConfigReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.GuideStepInfo, len(s.guideSteps))
	copy(out, s.guideSteps)
	return &configv1.GetGuideConfigReply{Steps: out}, nil
}
