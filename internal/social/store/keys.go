package store

// 社交服务的 Redis key 构造集中在本文件，命名与 TTL 规则改动只需修改此处。
//
// 注意：Boss 的 HP 与排行 ZSet 会被同一 Lua 脚本原子操作，
// 必须使用相同 {bossID} hash tag 保证在 Redis Cluster 下命中同一 slot。

// ChatRecentKey 返回频道最近消息缓存的 key；公会频道按 guildID 隔离。
func ChatRecentKey(channel string, guildID int64) string {
	if channel == "guild" {
		return "social:chat:recent:guild:" + itoa(guildID)
	}
	return "social:chat:recent:" + channel
}

// ChatRateLimitKey 返回玩家聊天频率限流 key。
func ChatRateLimitKey(playerID int64) string {
	return "quota:chat:" + itoa(playerID)
}

// FriendRequestQuotaKey 返回好友申请每日配额 key。
func FriendRequestQuotaKey(fromPlayerID int64, date string) string {
	return "quota:friend_req:" + itoa(fromPlayerID) + ":" + date
}

// FriendGiftSendQuotaKey 返回好友赠礼发送方每日配额 key。
func FriendGiftSendQuotaKey(fromPlayerID int64, date string) string {
	return "quota:gift:send:" + itoa(fromPlayerID) + ":" + date
}

// FriendGiftReceiveQuotaKey 返回好友赠礼接收方每日配额 key。
func FriendGiftReceiveQuotaKey(toPlayerID int64, date string) string {
	return "quota:gift:recv:" + itoa(toPlayerID) + ":" + date
}

// BossChallengeQuotaKey 返回玩家每日 Boss 挑战次数配额 key。
func BossChallengeQuotaKey(bossID string, playerID int64, date string) string {
	return "quota:boss_challenge:" + bossID + ":" + itoa(playerID) + ":" + date
}

// BossHPKey 返回 Boss 当前 HP 快照 key（带 hash tag 供多 key Lua 同槽）。
func BossHPKey(bossID string) string {
	return "social:boss:{" + bossID + "}:hp"
}

// BossRankKey 返回 Boss 伤害排行 ZSet key（与 HP key 同槽）。
func BossRankKey(bossID string) string {
	return "social:boss:{" + bossID + "}:rank"
}

// BossSettleLockKey 返回 Boss 结算互斥锁 key。
func BossSettleLockKey(bossID string) string {
	return "lock:social:boss_settle:" + bossID
}
