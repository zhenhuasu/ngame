package reward

import "testing"

// TestParseAndValidate 验证合法奖励解析、空配置回退以及非法负数/道具被拒绝。
func TestParseAndValidate(t *testing.T) {
	r, err := Parse(`{"gold":100,"diamond":5,"exp":20,"items":[{"item_id":1,"count":2}]}`)
	if err != nil {
		t.Fatalf("parse valid reward: %v", err)
	}
	if r.Gold != 100 || r.Diamond != 5 || r.Exp != 20 || len(r.Items) != 1 || r.Items[0].Count != 2 {
		t.Fatalf("unexpected reward: %+v", r)
	}
	if !(&Reward{}).IsEmpty() {
		t.Fatal("zero reward should be empty")
	}
	if _, err := Parse(`{"gold":-1}`); err == nil {
		t.Fatal("negative gold should fail")
	}
	if _, err := Parse(`{"items":[{"item_id":0,"count":1}]}`); err == nil {
		t.Fatal("zero item id should fail")
	}
}

// TestParseMapAndScale 验证奖励映射解析与按数量放大，供星级宝箱与道具使用复用。
func TestParseMapAndScale(t *testing.T) {
	m, err := ParseMap(`{"stars_3":{"gold":10,"items":[{"item_id":1,"count":1}]}}`)
	if err != nil {
		t.Fatalf("parse reward map: %v", err)
	}
	if m["stars_3"] == nil || m["stars_3"].Gold != 10 {
		t.Fatalf("unexpected map: %+v", m)
	}
	scaled := m["stars_3"].Scale(3)
	if scaled.Gold != 30 || len(scaled.Items) != 1 || scaled.Items[0].Count != 3 {
		t.Fatalf("unexpected scaled reward: %+v", scaled)
	}
	if _, err := ParseMap(`{"stars_3":`); err == nil {
		t.Fatal("invalid json should fail")
	}
}
