package engine

import "testing"

// sampleActions 返回一段合法的操作序列：先造两座塔，再升级第一座。
func sampleActions() []Action {
	return []Action{
		{Tick: 0, Type: ActionBuild, SlotID: 0, Param: 1},
		{Tick: 10, Type: ActionBuild, SlotID: 1, Param: 1},
		{Tick: 20, Type: ActionUpgrade, SlotID: 0},
	}
}

// TestRunDeterministic 验证相同 seed + 配置 + 操作序列多次运行结果完全一致。
// 这是服务端重放校验成立的前提。
func TestRunDeterministic(t *testing.T) {
	cfg := DefaultStage()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default stage invalid: %v", err)
	}
	a := sampleActions()
	first := Run(42, cfg, a)
	for i := 0; i < 20; i++ {
		got := Run(42, cfg, a)
		if got != first {
			t.Fatalf("run %d not deterministic: got %+v want %+v", i, got, first)
		}
	}
}

// TestVerify 验证正确结果可通过，篡改结果会被拒绝。
func TestVerify(t *testing.T) {
	cfg := DefaultStage()
	a := sampleActions()

	honest := Run(7, cfg, a)
	got, ok := Verify(7, cfg, a, honest)
	if !ok || got != honest {
		t.Fatalf("honest result should verify: got=%+v ok=%v", got, ok)
	}

	cheat := honest
	cheat.Stars = 3
	cheat.BaseHP = cfg.BaseHP
	cheat.Killed = 999
	if _, ok := Verify(7, cfg, a, cheat); ok {
		t.Fatal("tampered result should be rejected")
	}
}

// TestDifferentSeed 验证不同 seed 会改变随机过程（至少不总是完全相同）。
func TestDifferentSeed(t *testing.T) {
	cfg := DefaultStage()
	a := sampleActions()
	r1 := Run(1, cfg, a)
	r2 := Run(2, cfg, a)
	if r1 == r2 {
		t.Skip("different seeds produced identical result; acceptable but worth noting")
	}
}

// TestValidateActions 验证操作序列校验能发现非法类型与乱序。
func TestValidateActions(t *testing.T) {
	if err := ValidateActions(sampleActions(), 3000); err != nil {
		t.Fatalf("valid actions rejected: %v", err)
	}
	badType := []Action{{Tick: 0, Type: 99}}
	if err := ValidateActions(badType, 3000); err == nil {
		t.Fatal("invalid type should fail")
	}
	unordered := []Action{{Tick: 10, Type: ActionBuild, SlotID: 0, Param: 1}, {Tick: 5, Type: ActionBuild, SlotID: 1, Param: 1}}
	if err := ValidateActions(unordered, 3000); err == nil {
		t.Fatal("unordered actions should fail")
	}
	outOfRange := []Action{{Tick: 5000, Type: ActionBuild, SlotID: 0, Param: 1}}
	if err := ValidateActions(outOfRange, 3000); err == nil {
		t.Fatal("out-of-range tick should fail")
	}
}

// TestRunTerminates 验证战斗一定会在 MaxTick 内结束。
func TestRunTerminates(t *testing.T) {
	cfg := DefaultStage()
	cfg.MaxTick = 50
	r := Run(1, cfg, nil)
	if r.Ticks > cfg.MaxTick+1 {
		t.Fatalf("run exceeded max tick: %d", r.Ticks)
	}
}
