package engine

import (
	"reflect"
	"testing"
)

// TestApplyTowerLevelsDeterministic 验证等级成长按整数万分比生效，且不改动原配置。
func TestApplyTowerLevelsDeterministic(t *testing.T) {
	cfg := DefaultStage()
	base := cfg.Towers[0]
	growth := []TowerGrowth{{TowerID: 1, MaxLevel: 5, DamageGrowthBP: 2000, RangeGrowthBP: 500, IntervalReductionTicks: 1}}
	out := ApplyTowerLevels(cfg, growth, map[int32]int32{1: 3})
	got := out.Towers[0]
	if got.Damage != base.Damage*14000/10000 {
		t.Fatalf("unexpected damage: got %d want %d", got.Damage, base.Damage*14000/10000)
	}
	if got.Range != base.Range*11000/10000 {
		t.Fatalf("unexpected range: got %d want %d", got.Range, base.Range*11000/10000)
	}
	if got.IntervalTicks != base.IntervalTicks-2 {
		t.Fatalf("unexpected interval: got %d want %d", got.IntervalTicks, base.IntervalTicks-2)
	}
	if cfg.Towers[0] != base {
		t.Fatal("input config should not be mutated")
	}
	again := ApplyTowerLevels(cfg, growth, map[int32]int32{1: 3})
	if !reflect.DeepEqual(again, out) {
		t.Fatal("same inputs must produce identical effective config")
	}
}

// TestApplyTowerLevelsDefaultsAndClamp 验证等级缺省、上限截断与旧配置兼容。
func TestApplyTowerLevelsDefaultsAndClamp(t *testing.T) {
	cfg := DefaultStage()
	growth := []TowerGrowth{{TowerID: 1, MaxLevel: 2, DamageGrowthBP: 5000, IntervalReductionTicks: 100}}
	out := ApplyTowerLevels(cfg, growth, map[int32]int32{1: 99})
	if out.Towers[0].Damage != cfg.Towers[0].Damage*15000/10000 {
		t.Fatalf("level should clamp to max: %+v", out.Towers[0])
	}
	if out.Towers[0].IntervalTicks != 1 {
		t.Fatalf("interval should clamp to 1: %d", out.Towers[0].IntervalTicks)
	}
	unchanged := ApplyTowerLevels(cfg, nil, nil)
	if unchanged.Towers[0] != cfg.Towers[0] {
		t.Fatalf("no growth should keep tower unchanged: %+v", unchanged.Towers[0])
	}
}
