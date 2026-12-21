package risk

import "testing"

// TestSampledBoundaries 验证抽样边界：0 必不抽中、1 必抽中、同 ID 结果稳定。
func TestSampledBoundaries(t *testing.T) {
	if Sampled("battle-1", 0) {
		t.Fatal("rate 0 must never sample")
	}
	if !Sampled("battle-1", 1) {
		t.Fatal("rate 1 must always sample")
	}
	first := Sampled("battle-1", 0.3)
	for i := 0; i < 20; i++ {
		if Sampled("battle-1", 0.3) != first {
			t.Fatal("sampling must be deterministic for same battle id")
		}
	}
}

// TestSampledDistribution 粗略验证抽样比例合理（大数下偏差不超过 0.1）。
func TestSampledDistribution(t *testing.T) {
	const n = 10000
	hits := 0
	for i := 0; i < n; i++ {
		if Sampled(string(rune('a'+i%26))+string(rune(i)), 0.2) {
			hits++
		}
	}
	ratio := float64(hits) / n
	if ratio < 0.1 || ratio > 0.3 {
		t.Fatalf("sample ratio out of expected range: %f", ratio)
	}
}
