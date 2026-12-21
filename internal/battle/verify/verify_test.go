package verify

import (
	"testing"

	"ngame/engine"
)

// TestDecide 验证三种模式的决策：full 必重放、rule 必不重放、sample 稳定抽样。
func TestDecide(t *testing.T) {
	if d := Decide(ModeFull, "b1", 0); !d.Replay {
		t.Fatal("full mode must replay")
	}
	if d := Decide(ModeRule, "b1", 1); d.Replay {
		t.Fatal("rule mode must not replay")
	}
	if d := Decide(ModeSample, "b1", 1); !d.Replay {
		t.Fatal("sample rate 1 must replay")
	}
	if d := Decide(ModeSample, "b1", 0); d.Replay {
		t.Fatal("sample rate 0 must not replay")
	}
	// 同一 battle_id 结果必须稳定
	first := Decide(ModeSample, "battle-stable-id", 0.5).Replay
	for i := 0; i < 20; i++ {
		if Decide(ModeSample, "battle-stable-id", 0.5).Replay != first {
			t.Fatal("sampling must be deterministic for same battle id")
		}
	}
}

// TestRuleCheck 验证规则校验对合法结果的放行与典型作弊结果的拒绝。
func TestRuleCheck(t *testing.T) {
	cfg := engine.DefaultStage()
	actions := []engine.Action{{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1}}
	actual := engine.Run(12345, cfg, actions)

	if err := RuleCheck(cfg, actual, actions); err != nil {
		t.Fatalf("engine result should pass rule check: %v", err)
	}

	// 构造一个合法通关结果
	good := engine.Result{
		Won: true, Stars: 3, Killed: 15, Leaked: 0,
		BaseHP: cfg.BaseHP, Ticks: 300, Gold: cfg.StartGold,
	}
	if err := RuleCheck(cfg, good, actions); err != nil {
		t.Fatalf("good result should pass: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*engine.Result)
	}{
		{"stars out of range", func(r *engine.Result) { r.Stars = 4 }},
		{"base hp out of range", func(r *engine.Result) { r.BaseHP = cfg.BaseHP + 1 }},
		{"killed exceeds total", func(r *engine.Result) { r.Killed = 16 }},
		{"negative ticks", func(r *engine.Result) { r.Ticks = -1 }},
		{"ticks beyond max", func(r *engine.Result) { r.Ticks = cfg.MaxTick + 1 }},
		{"stars inconsistent with hp", func(r *engine.Result) { r.BaseHP = cfg.BaseHP / 2; r.Stars = 3 }},
		{"won not accounting enemies", func(r *engine.Result) { r.Killed = 14 }},
		{"lost with stars", func(r *engine.Result) { r.Won = false; r.Ticks = cfg.MaxTick }},
		{"lost ended early", func(r *engine.Result) { r.Won = false; r.Stars = 0; r.Ticks = 10 }},
		{"gold exceeds upper bound", func(r *engine.Result) { r.Gold = cfg.StartGold + 15*10 + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := good
			tc.mut(&r)
			if err := RuleCheck(cfg, r, actions); err == nil {
				t.Fatalf("expected reject for %s", tc.name)
			}
		})
	}
}
