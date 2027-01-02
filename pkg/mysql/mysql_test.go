package mysql

import (
	"testing"

	"ngame/internal/testkit"
)

// probeRow 是主从路由测试使用的最小表模型。
type probeRow struct {
	ID  int64 `gorm:"primaryKey"`
	Val string
}

// TestPrimaryRoutesReadToPrimary 验证主线普通读命中副本，而 Primary 强制命中主库。
func TestPrimaryRoutesReadToPrimary(t *testing.T) {
	pair := testkit.OpenSQLiteWithReplica(t, "probe")
	testkit.Migrate(t, pair.Primary, &probeRow{})
	testkit.Migrate(t, pair.Replica, &probeRow{})
	if err := pair.Primary.Create(&probeRow{ID: 1, Val: "primary"}).Error; err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	if err := pair.Replica.Create(&probeRow{ID: 1, Val: "replica"}).Error; err != nil {
		t.Fatalf("seed replica: %v", err)
	}

	var replicaRow probeRow
	if err := pair.Resolved.Table("probe_rows").Where("id = ?", 1).Take(&replicaRow).Error; err != nil {
		t.Fatalf("replica read: %v", err)
	}
	if replicaRow.Val != "replica" {
		t.Fatalf("default read should hit replica, got %q", replicaRow.Val)
	}

	var primaryRow probeRow
	if err := Primary(pair.Resolved).Table("probe_rows").Where("id = ?", 1).Take(&primaryRow).Error; err != nil {
		t.Fatalf("primary read: %v", err)
	}
	if primaryRow.Val != "primary" {
		t.Fatalf("Primary read should hit primary, got %q", primaryRow.Val)
	}
}

// TestPrimaryNilSafe 验证传入 nil 时返回 nil，避免仓储未初始化场景 panic。
func TestPrimaryNilSafe(t *testing.T) {
	if Primary(nil) != nil {
		t.Fatal("Primary(nil) should return nil")
	}
}
