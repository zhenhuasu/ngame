package outbox

import "testing"

// TestNewStoreWithTable 验证默认表名与 Vitess 跨 keyspace 限定表名的回退/保留行为。
func TestNewStoreWithTable(t *testing.T) {
	if s := NewStoreWithTable(nil, ""); s.table != "outbox_event" {
		t.Fatalf("empty table should default to outbox_event, got %q", s.table)
	}
	if s := NewStore(nil); s.table != "outbox_event" {
		t.Fatalf("NewStore should use outbox_event, got %q", s.table)
	}
	s := NewStoreWithTable(nil, "global.outbox_event")
	if s.table != "global.outbox_event" {
		t.Fatalf("unexpected table %q", s.table)
	}
	// 自定义表名由 SQL 迁移管理，AutoMigrate 必须直接跳过（即使 db 为 nil 也不能报错/崩溃）
	if err := s.AutoMigrate(); err != nil {
		t.Fatalf("custom table AutoMigrate should be no-op, got %v", err)
	}
}
