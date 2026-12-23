package reconcile

import "testing"

// TestNewDefaults 验证 Runner 在未配置批次时的默认值，并保证 globalDB 回退到 db。
func TestNewDefaults(t *testing.T) {
	r := New(nil, nil, nil, 0, 0)
	if r.batchSize != 500 || r.sampleLimit != 20 {
		t.Fatalf("unexpected defaults: batch=%d sample=%d", r.batchSize, r.sampleLimit)
	}
	if r.globalDB != r.db {
		t.Fatal("globalDB should fallback to db")
	}
}
