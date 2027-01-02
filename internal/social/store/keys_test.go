package store

import (
	"testing"

	redisx "ngame/pkg/redis"
)

// TestBossKeysShareClusterSlot 验证 Boss HP 与排行 key 使用相同 hash tag，满足 Cluster 多 key Lua 约束。
func TestBossKeysShareClusterSlot(t *testing.T) {
	hp := BossHPKey("boss-1")
	rank := BossRankKey("boss-1")
	if !redisx.SameSlot(hp, rank) {
		t.Fatalf("boss lua keys must share slot: hp=%s slot=%d rank=%s slot=%d",
			hp, redisx.HashSlot(hp), rank, redisx.HashSlot(rank))
	}
	if redisx.SameSlot(hp, BossRankKey("boss-2")) {
		t.Fatalf("different bosses should not share slot: %s", hp)
	}
}

// TestKeysStableFormat 验证 key 命名格式稳定，避免升级后缓存/配额键漂移。
func TestKeysStableFormat(t *testing.T) {
	if got := ChatRecentKey("guild", 42); got != "social:chat:recent:guild:42" {
		t.Fatalf("ChatRecentKey=%q", got)
	}
	if got := ChatRecentKey("world", 0); got != "social:chat:recent:world" {
		t.Fatalf("ChatRecentKey=%q", got)
	}
	if got := ChatRateLimitKey(1001); got != "quota:chat:1001" {
		t.Fatalf("ChatRateLimitKey=%q", got)
	}
	if got := FriendRequestQuotaKey(1001, "20260101"); got != "quota:friend_req:1001:20260101" {
		t.Fatalf("FriendRequestQuotaKey=%q", got)
	}
	if got := BossChallengeQuotaKey("boss-1", 1001, "20260101"); got != "quota:boss_challenge:boss-1:1001:20260101" {
		t.Fatalf("BossChallengeQuotaKey=%q", got)
	}
	if got := BossSettleLockKey("boss-1"); got != "lock:social:boss_settle:boss-1" {
		t.Fatalf("BossSettleLockKey=%q", got)
	}
}
