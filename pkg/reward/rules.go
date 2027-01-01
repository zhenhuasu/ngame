package reward

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// RankRule 描述赛季某个名次区间对应的奖励。
//
// 使用名次区间而非固定名次，便于运营配置“第 1 名”“2~10 名”等档位；
// 名次区间在创建赛季时校验不重叠，避免结算时同一名次命中多档。
type RankRule struct {
	RankFrom int32  `json:"rank_from"`
	RankTo   int32  `json:"rank_to"`
	Reward   Reward `json:"reward"`
}

// ParseRankRules 解析并校验赛季名次奖励规则 JSON。
//
// 空字符串表示不发奖，合法；非法 JSON、负数奖励、反向/重叠区间直接报错，
// 把配置错误拦截在管理端创建阶段，避免赛季结算时才暴露导致全服发奖失败。
func ParseRankRules(raw string) ([]RankRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rules []RankRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, fmt.Errorf("parse reward rules: %w", err)
	}
	sorted := make([]RankRule, len(rules))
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
func RewardForRank(rules []RankRule, rank int32) *Reward {
	for i := range rules {
		if rank >= rules[i].RankFrom && rank <= rules[i].RankTo {
			rw := rules[i].Reward
			return &rw
		}
	}
	return nil
}
