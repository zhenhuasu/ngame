package reward

import "testing"

// TestParseRankRules 验证空规则、合法规则、非法 JSON、负奖励、反向/重叠区间均按预期处理。
func TestParseRankRules(t *testing.T) {
	if rules, err := ParseRankRules("  "); err != nil || rules != nil {
		t.Fatalf("empty rules want nil,nil got %v,%v", rules, err)
	}
	rules, err := ParseRankRules(`[{"rank_from":2,"rank_to":10,"reward":{"gold":50}},{"rank_from":1,"rank_to":1,"reward":{"diamond":5}}]`)
	if err != nil || len(rules) != 2 {
		t.Fatalf("valid rules parse failed: rules=%+v err=%v", rules, err)
	}
	invalid := []string{
		`{bad`,
		`[{"rank_from":0,"rank_to":1,"reward":{"gold":1}}]`,
		`[{"rank_from":3,"rank_to":1,"reward":{"gold":1}}]`,
		`[{"rank_from":1,"rank_to":1,"reward":{"gold":-1}}]`,
		`[{"rank_from":1,"rank_to":3,"reward":{"gold":1}},{"rank_from":3,"rank_to":5,"reward":{"gold":2}}]`,
	}
	for _, raw := range invalid {
		if _, err := ParseRankRules(raw); err == nil {
			t.Fatalf("invalid rules should fail: %s", raw)
		}
	}
}

// TestRewardForRank 验证名次区间边界命中与未命中返回 nil。
func TestRewardForRank(t *testing.T) {
	rules, err := ParseRankRules(`[{"rank_from":1,"rank_to":1,"reward":{"gold":100}},{"rank_from":2,"rank_to":3,"reward":{"diamond":5}}]`)
	if err != nil {
		t.Fatalf("parse rules: %v", err)
	}
	if rw := RewardForRank(rules, 1); rw == nil || rw.Gold != 100 || rw.Diamond != 0 {
		t.Fatalf("rank 1 reward unexpected: %+v", rw)
	}
	if rw := RewardForRank(rules, 2); rw == nil || rw.Diamond != 5 {
		t.Fatalf("rank 2 reward unexpected: %+v", rw)
	}
	if rw := RewardForRank(rules, 3); rw == nil || rw.Diamond != 5 {
		t.Fatalf("rank 3 boundary should hit: %+v", rw)
	}
	for _, rank := range []int32{0, 4} {
		if rw := RewardForRank(rules, rank); rw != nil {
			t.Fatalf("rank %d should not hit, got %+v", rank, rw)
		}
	}
}
