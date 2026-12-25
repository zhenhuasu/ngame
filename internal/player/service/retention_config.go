// Package service 实现留存配置读取、服务端时区与周期键计算。
package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/reward"
)

// nowTime 返回服务端当前时间；测试通过注入 s.now 固定日期验证跨天与周期切换。
func (s *Service) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// loadSigninConfig 读取签到配置并缓存。配置不可用时返回错误，由调用方降级或拒绝。
func (s *Service) loadSigninConfig(ctx context.Context) (*configv1.SigninConfigInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var info configv1.SigninConfigInfo
	found, err := s.retentionCache.GetOrLoadJSON(ctx, "signin", &info,
		func(ctx context.Context) (any, bool, error) {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.GetSigninConfig(callCtx, &configv1.GetSigninConfigRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply, true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load signin config failed")
	}
	if !found {
		return &configv1.SigninConfigInfo{}, nil
	}
	return &info, nil
}

// loadQuests 读取任务配置并缓存。
func (s *Service) loadQuests(ctx context.Context) ([]*configv1.QuestConfigInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var list []*configv1.QuestConfigInfo
	_, err := s.retentionCache.GetOrLoadJSON(ctx, "quests", &list,
		func(ctx context.Context) (any, bool, error) {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.ListQuests(callCtx, &configv1.ListQuestsRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply.GetQuests(), true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load quest config failed")
	}
	return list, nil
}

// loadAchievements 读取成就配置并缓存。
func (s *Service) loadAchievements(ctx context.Context) ([]*configv1.AchievementConfigInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var list []*configv1.AchievementConfigInfo
	_, err := s.retentionCache.GetOrLoadJSON(ctx, "achievements", &list,
		func(ctx context.Context) (any, bool, error) {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.ListAchievements(callCtx, &configv1.ListAchievementsRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply.GetAchievements(), true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load achievement config failed")
	}
	return list, nil
}

// loadGuideSteps 读取新手引导步骤配置并缓存。
func (s *Service) loadGuideSteps(ctx context.Context) ([]*configv1.GuideStepInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var list []*configv1.GuideStepInfo
	_, err := s.retentionCache.GetOrLoadJSON(ctx, "guide", &list,
		func(ctx context.Context) (any, bool, error) {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.GetGuideConfig(callCtx, &configv1.GetGuideConfigRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply.GetSteps(), true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load guide config failed")
	}
	return list, nil
}

// retentionLocation 按签到配置的时区解析位置；时区非法时回落北京时间，
// 保证所有每日/每周边界都由服务端统一计算，客户端无法通过改本地时间影响重置。
func (s *Service) retentionLocation(ctx context.Context) *time.Location {
	tz := "Asia/Shanghai"
	if cfg, err := s.loadSigninConfig(ctx); err == nil && strings.TrimSpace(cfg.GetTimezone()) != "" {
		tz = strings.TrimSpace(cfg.GetTimezone())
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	if tz == "Asia/Shanghai" {
		return time.FixedZone("CST", 8*3600)
	}
	return time.UTC
}

// periodKey 计算任务周期键：每日按日期、每周按 ISO 周、一次性任务固定 once。
func periodKey(period string, t time.Time) string {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "weekly":
		y, w := t.ISOWeek()
		return fmt.Sprintf("weekly:%04d-W%02d", y, w)
	case "once":
		return "once"
	default:
		return "daily:" + t.Format("2006-01-02")
	}
}

// cycleDayIndex 把连续签到天数映射到周期内第几天（1..cycleDays）。
func cycleDayIndex(streak, cycleDays int32) int32 {
	if cycleDays <= 0 {
		cycleDays = 1
	}
	if streak <= 0 {
		return 1
	}
	idx := (streak-1)%cycleDays + 1
	if idx <= 0 {
		idx += cycleDays
	}
	return idx
}

// mergeRewards 合并每日与连续签到奖励，并按道具 ID 累加数量，
// 避免两份奖励含同一道具时下游幂等键冲突丢掉其中一份。
func mergeRewards(a, b *reward.Reward) *reward.Reward {
	out := &reward.Reward{}
	add := func(r *reward.Reward) {
		if r == nil {
			return
		}
		out.Gold += r.Gold
		out.Diamond += r.Diamond
		out.Exp += r.Exp
		for _, it := range r.Items {
			found := false
			for i := range out.Items {
				if out.Items[i].ItemID == it.ItemID {
					out.Items[i].Count += it.Count
					found = true
					break
				}
			}
			if !found {
				out.Items = append(out.Items, it)
			}
		}
	}
	add(a)
	add(b)
	return out
}

// pickReward 从“档位字符串 -> 奖励”映射中取指定档位，未配置返回空奖励。
func pickReward(m map[string]*reward.Reward, key string) *reward.Reward {
	if m == nil {
		return &reward.Reward{}
	}
	if r := m[key]; r != nil {
		return r
	}
	return &reward.Reward{}
}

// toItemRewards 将奖励道具转换为 proto 响应结构。
func toItemRewards(items []reward.Item) []*playerv1.ItemReward {
	out := make([]*playerv1.ItemReward, 0, len(items))
	for _, it := range items {
		out = append(out, &playerv1.ItemReward{ItemId: it.ItemID, Count: it.Count})
	}
	return out
}
