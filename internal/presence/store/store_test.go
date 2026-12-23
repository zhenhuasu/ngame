package store

import (
	"testing"
	"time"
)

// TestShardIndexStableAndBounded 验证分片映射稳定、落在合法范围内且能分散到多个分片。
func TestShardIndexStableAndBounded(t *testing.T) {
	const shards = 64
	first := shardIndex(410322957202624512, shards)
	if first < 0 || first >= shards {
		t.Fatalf("shard out of range: %d", first)
	}
	if got := shardIndex(410322957202624512, shards); got != first {
		t.Fatalf("shard not stable: got %d want %d", got, first)
	}
	seen := make(map[int]struct{})
	for id := int64(1); id <= 256; id++ {
		idx := shardIndex(id, shards)
		if idx < 0 || idx >= shards {
			t.Fatalf("shard out of range for %d: %d", id, idx)
		}
		seen[idx] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("expected ids to spread across shards, got %d", len(seen))
	}
}

// TestKeys 验证在线 key 按 Region 与分片区分，峰值 key 按 Region 区分。
func TestKeys(t *testing.T) {
	if got := onlineKey("region1", 7); got != "presence:online:region1:7" {
		t.Fatalf("unexpected online key: %s", got)
	}
	if got := peakKey("region1"); got != "presence:peak:region1" {
		t.Fatalf("unexpected peak key: %s", got)
	}
}

// TestSnapshotCodec 验证快照 JSON 编解码，并保证缺失的 Regions 被初始化为空 map。
func TestSnapshotCodec(t *testing.T) {
	in := &Snapshot{
		Total:       9,
		Regions:     map[string]RegionStats{"region1": {Online: 9, Peak: 12}},
		UpdatedAtMs: 1700000000000,
	}
	raw, err := encodeSnapshot(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out, err := decodeSnapshot(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Total != in.Total || out.UpdatedAtMs != in.UpdatedAtMs || out.Regions["region1"].Online != 9 || out.Regions["region1"].Peak != 12 {
		t.Fatalf("snapshot mismatch: %+v", out)
	}
	empty, err := decodeSnapshot([]byte(`{"total":0}`))
	if err != nil {
		t.Fatalf("decode empty: %v", err)
	}
	if empty.Regions == nil {
		t.Fatal("nil regions should be initialized")
	}
}

// TestNewDefaults 验证 Store 对非法配置回退到默认值，避免零值导致除零或立即过期。
func TestNewDefaults(t *testing.T) {
	s := New(nil, 0, 0, 0)
	if s.shards != 64 || s.ttl != 90*time.Second || s.snapshotTTL != time.Hour {
		t.Fatalf("unexpected defaults: shards=%d ttl=%v snapshotTTL=%v", s.shards, s.ttl, s.snapshotTTL)
	}
}
