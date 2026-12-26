package model

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ngame/pkg/reward"
)

// RewardRule 描述赛季某个名次区间对应的奖励。
//
// 使用名次区间而非固定名次，便于运营配置“第 1 名”“2~10 名”等档位；
// 名次区间在 CreateSeason 时校验不重叠，避免结算时同一名次命中多档。
type RewardRule struct {
	RankFrom int32         `json:"rank_from"`
	RankTo   int32         `json:"rank_to"`
	Reward   reward.Reward `json:"reward"`
}

// ParseRewardRules 解析并校验赛季奖励规则 JSON。
//
// 空字符串表示不发奖，合法；非法 JSON、负数奖励、反向/重叠区间直接报错，
// 防止错误配置在赛季结算时才暴露导致全服发奖失败。
func ParseRewardRules(raw string) ([]RewardRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rules []RewardRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, fmt.Errorf("parse reward rules: %w", err)
	}
	sorted := make([]RewardRule, len(rules))
	copy(sorted, rules)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RankFrom < sorted[j].RankFrom })
	for i := range rules {
		r := rules[i]
		if r.RankFrom < 1 || r.RankTo < r.RankFrom {
			return nil, fmt.Errorf("invalid reward rank range [%d,%d]", r.RankFrom, r.RankTo)
		}
		if err := r.Reward.Validate(); err != nil {
			return nil, fmt.Errorf("reward rule [%d,%d]: %w", r.RankFrom, r.RankTo, err)
		}
	}
	for i := 1; i < len(sorted); i++ {
		if sorted[i].RankFrom <= sorted[i-1].RankTo {
			return nil, fmt.Errorf("overlapping reward rank ranges [%d,%d] and [%d,%d]",
				sorted[i-1].RankFrom, sorted[i-1].RankTo, sorted[i].RankFrom, sorted[i].RankTo)
		}
	}
	return rules, nil
}

// RewardForRank 返回指定名次命中的奖励；未命中任何档位返回 nil。
func RewardForRank(rules []RewardRule, rank int32) *reward.Reward {
	for i := range rules {
		if rank >= rules[i].RankFrom && rank <= rules[i].RankTo {
			rw := rules[i].Reward
			return &rw
		}
	}
	return nil
}
