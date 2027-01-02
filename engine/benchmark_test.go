package engine

import "testing"

// BenchmarkRunReplay 测量一局默认关卡确定性重放的模拟开销，作为 battle 校验链路性能基线。
func BenchmarkRunReplay(b *testing.B) {
	cfg := DefaultStage()
	actions := sampleActions()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Run(42, cfg, actions)
	}
}

// BenchmarkVerifyReplay 测量服务端重放校验（Run + 结果比对）开销，用于评估结算尾延迟。
func BenchmarkVerifyReplay(b *testing.B) {
	cfg := DefaultStage()
	actions := sampleActions()
	result := Run(42, cfg, actions)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := Verify(42, cfg, actions, result); !ok {
			b.Fatal("honest replay should verify")
		}
	}
}
