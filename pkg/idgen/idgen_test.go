package idgen

import "testing"

// TestSnowflakeUniqueAndOrdered 验证雪花 ID 在并发压力之外的基本性质：唯一且单调递增。
func TestSnowflakeUniqueAndOrdered(t *testing.T) {
	s := NewSnowflake(3)
	seen := make(map[int64]struct{}, 5000)
	var prev int64
	for i := 0; i < 5000; i++ {
		id := s.Next()
		if id <= prev {
			t.Fatalf("id not increasing at %d: prev=%d id=%d", i, prev, id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate id: %d", id)
		}
		seen[id] = struct{}{}
		prev = id
	}
}
