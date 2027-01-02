package redis

import "testing"

// TestHashSlotMatchesRedisCluster 验证已知 key 的槽位符合 Redis Cluster 参考实现。
func TestHashSlotMatchesRedisCluster(t *testing.T) {
	cases := map[string]int{
		"":                     0,
		"123456789":            12739,
		"foo":                  12182,
		"foobar":               12325,
		"foo{bar}{zap}":        5061,
		"{user1000}.following": 3443,
		"{user1000}.followers": 3443,
		"foo{}{bar}":           8363,
		"foo{{bar}}zap":        4015,
		"foo{bar}{zap}:suffix": 5061,
	}
	for key, want := range cases {
		if got := HashSlot(key); got != want {
			t.Fatalf("HashSlot(%q)=%d want %d", key, got, want)
		}
	}
	if !SameSlot("social:boss:{b1}:hp", "social:boss:{b1}:rank") {
		t.Fatal("boss keys with same hash tag must share slot")
	}
	if SameSlot("social:boss:{b1}:hp", "social:boss:{b2}:rank") {
		t.Fatal("boss keys with different hash tag must not share slot")
	}
}
