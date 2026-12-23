// Package store 实现在线状态的 Redis 存储与在线人数聚合读取。
//
// 在线集合按 Region + 分片 ZSET 存储，避免 50 万在线时出现单 key 热点；
// 聚合结果写入快照 key，查询接口只读取快照而不扫描在线集合。
package store

import "encoding/json"

// 在线状态相关的 Redis key 前缀。在线状态可丢失/可重建，不涉及资金数据。
const (
	onlineKeyPrefix = "presence:online:"
	snapshotKey     = "presence:snapshot"
	peakKeyPrefix   = "presence:peak:"
	aggregateLock   = "presence:aggregate:lock"
)

// RegionStats 是单个 Region 的在线快照。
type RegionStats struct {
	Online int64 `json:"online"`
	Peak   int64 `json:"peak"`
}

// Snapshot 是一次聚合得到的全局在线快照。
//
// UpdatedAtMs 使用毫秒时间戳，查询侧据此判断快照是否过期（stale），
// 这样即使 presence 聚合任务全部停止，也能通过旧时间戳发现数据不再更新。
type Snapshot struct {
	Total       int64                  `json:"total"`
	Regions     map[string]RegionStats `json:"regions"`
	UpdatedAtMs int64                  `json:"updated_at_ms"`
}

// encodeSnapshot 将快照序列化为 JSON，供 Redis 存储。
func encodeSnapshot(snap *Snapshot) ([]byte, error) {
	return json.Marshal(snap)
}

// decodeSnapshot 将 Redis 中的 JSON 还原为快照。
func decodeSnapshot(raw []byte) (*Snapshot, error) {
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	if snap.Regions == nil {
		snap.Regions = make(map[string]RegionStats)
	}
	return &snap, nil
}
