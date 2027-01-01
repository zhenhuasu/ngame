package outbox

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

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

// newOutboxTestDB 创建独立文件 SQLite 测试库，避免内存库多连接共享问题。
func newOutboxTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// newOutboxTestStore 创建带选项的测试 Store 并自动迁移表结构。
func newOutboxTestStore(t *testing.T, opts RelayOptions) (*Store, *gorm.DB) {
	t.Helper()
	db := newOutboxTestDB(t)
	store := NewStoreWithTable(db, "")
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("migrate outbox: %v", err)
	}
	if opts.Owner == "" {
		opts.Owner = "owner-" + t.Name()
	}
	store.SetRelayOptions(opts)
	return store, db
}

// addTestEvent 写入一条立即到期的 pending 测试事件。
func addTestEvent(t *testing.T, store *Store, id int64, partition string) {
	t.Helper()
	now := time.Now().Add(-time.Second)
	evt := &Event{
		ID:           id,
		Subject:      "battle.settled",
		PartitionKey: partition,
		Payload:      []byte(fmt.Sprintf(`{"id":%d}`, id)),
		Status:       StatusPending,
		CreatedAt:    now,
		NextRetryAt:  now,
	}
	if err := store.Add(context.Background(), evt); err != nil {
		t.Fatalf("add event %d: %v", id, err)
	}
}

// loadEvent 读取事件当前数据库状态。
func loadEvent(t *testing.T, db *gorm.DB, id int64) Event {
	t.Helper()
	var evt Event
	if err := db.Table("outbox_event").Where("id = ?", id).Take(&evt).Error; err != nil {
		t.Fatalf("load event %d: %v", id, err)
	}
	return evt
}

// TestRelayTwoPhasePublishesAndCommitsLockBeforePublish 验证抢占事务在发布前已提交：
// publish 回调中能看到 locked_until/lock_owner，其他实例不会被抢走同一批事件，
// 发布成功后状态为 published 且清空锁字段。
func TestRelayTwoPhasePublishesAndCommitsLockBeforePublish(t *testing.T) {
	store, db := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Lease: 30 * time.Second})
	addTestEvent(t, store, 1, "p1")
	addTestEvent(t, store, 2, "p2")

	// 第二个实例模拟多副本，owner 不同但同一个 SQLite 文件库。
	other := NewStoreWithTable(db, "")
	other.SetRelayOptions(RelayOptions{Owner: "inst-b", Lease: 30 * time.Second})

	var publishedIDs []int64
	n, err := store.RelayOnce(context.Background(), func(ctx context.Context, subject, key string, payload []byte) error {
		id := int64(payload[len(payload)-2] - '0')
		evt := loadEvent(t, db, id)
		if evt.Status != StatusPending || evt.LockedUntil == nil || evt.LockOwner != "inst-a" {
			t.Errorf("event %d should be locked and committed before publish, got %+v", id, evt)
		}
		// 租约有效期内其他实例不应重复抢占这批事件。
		otherN, otherErr := other.RelayOnce(ctx, func(context.Context, string, string, []byte) error {
			t.Error("other instance should not publish leased events")
			return nil
		}, 10)
		if otherErr != nil || otherN != 0 {
			t.Errorf("other instance claimed leased events: n=%d err=%v", otherN, otherErr)
		}
		publishedIDs = append(publishedIDs, id)
		return nil
	}, 10)
	if err != nil || n != 2 {
		t.Fatalf("relay want n=2 err=nil, got n=%d err=%v", n, err)
	}
	if len(publishedIDs) != 2 || publishedIDs[0] != 1 || publishedIDs[1] != 2 {
		t.Fatalf("unexpected publish order: %v", publishedIDs)
	}
	for _, id := range []int64{1, 2} {
		evt := loadEvent(t, db, id)
		if evt.Status != StatusPublished || evt.PublishedAt == nil || evt.LockedUntil != nil || evt.LockOwner != "" {
			t.Fatalf("event %d should be published and unlocked, got %+v", id, evt)
		}
	}
}

// TestRelayLeaseExpiryTakeover 验证租约过期后其他实例可接管重投，旧实例确认不会覆盖新状态。
func TestRelayLeaseExpiryTakeover(t *testing.T) {
	storeA, db := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Lease: 30 * time.Second})
	addTestEvent(t, storeA, 1, "p1")

	claimed, err := storeA.claim(context.Background(), 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim want 1 got %d err=%v", len(claimed), err)
	}
	// 模拟实例 A 崩溃：租约已过期但仍保留旧 owner，实例 B 应可接管。
	past := time.Now().Add(-time.Minute)
	if err := db.Table("outbox_event").Where("id = ?", 1).
		Updates(map[string]any{"locked_until": past}).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	storeB := NewStoreWithTable(db, "")
	storeB.SetRelayOptions(RelayOptions{Owner: "inst-b", Lease: 30 * time.Second})
	n, err := storeB.RelayOnce(context.Background(), func(context.Context, string, string, []byte) error {
		return nil
	}, 10)
	if err != nil || n != 1 {
		t.Fatalf("takeover relay want n=1 err=nil, got n=%d err=%v", n, err)
	}
	evt := loadEvent(t, db, 1)
	if evt.Status != StatusPublished || evt.LockOwner != "" || evt.LockedUntil != nil {
		t.Fatalf("event should be published by new owner, got %+v", evt)
	}

	// 旧实例 A 的确认必须因 owner 不匹配而失效（rows affected=0），不得覆盖已发布状态。
	affected, err := storeA.markPublished(context.Background(), &Event{ID: 1})
	if err != nil {
		t.Fatalf("stale confirm: %v", err)
	}
	if affected != 0 {
		t.Fatalf("stale owner markPublished should affect 0 rows, got %d", affected)
	}
}

// TestRelayFailureBackoffAndRetry 验证发布失败后清锁、递增重试并指数退避，到期后可再次抢占成功。
func TestRelayFailureBackoffAndRetry(t *testing.T) {
	store, db := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Lease: 30 * time.Second})
	addTestEvent(t, store, 1, "p1")

	attempts := 0
	failPublish := func(context.Context, string, string, []byte) error {
		attempts++
		return errors.New("broker down")
	}
	n, err := store.RelayOnce(context.Background(), failPublish, 10)
	if err != nil || n != 0 {
		t.Fatalf("failed relay want n=0 err=nil, got n=%d err=%v", n, err)
	}
	evt := loadEvent(t, db, 1)
	if evt.Status != StatusPending || evt.RetryCount != 1 || evt.LockedUntil != nil || evt.LockOwner != "" {
		t.Fatalf("failed event should be pending, unlocked and retry_count=1, got %+v", evt)
	}
	if !evt.NextRetryAt.After(time.Now()) {
		t.Fatalf("next_retry_at should be in the future, got %v", evt.NextRetryAt)
	}
	// 退避窗口内不会立刻重试，避免下游故障时热循环空转。
	n, err = store.RelayOnce(context.Background(), failPublish, 10)
	if err != nil || n != 0 || attempts != 1 {
		t.Fatalf("backoff window should skip event: n=%d err=%v attempts=%d", n, err, attempts)
	}

	// 将 next_retry_at 推进到过去，模拟退避到期后重试成功。
	if err := db.Table("outbox_event").Where("id = ?", 1).
		Update("next_retry_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatalf("rewind retry: %v", err)
	}
	n, err = store.RelayOnce(context.Background(), func(context.Context, string, string, []byte) error {
		return nil
	}, 10)
	if err != nil || n != 1 {
		t.Fatalf("retry after backoff want n=1 err=nil, got n=%d err=%v", n, err)
	}
	evt = loadEvent(t, db, 1)
	if evt.Status != StatusPublished || evt.RetryCount != 1 {
		t.Fatalf("event should be published with retry_count preserved, got %+v", evt)
	}
}

// TestRelayContextCancelReleasesLocks 验证进程取消时释放已抢占但未发布的事件，且不增加重试计数，
// 便于重启后立即重投。
func TestRelayContextCancelReleasesLocks(t *testing.T) {
	store, db := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Lease: 30 * time.Second})
	addTestEvent(t, store, 1, "p1")
	addTestEvent(t, store, 2, "p2")

	ctx, cancel := context.WithCancel(context.Background())
	n, err := store.RelayOnce(ctx, func(ctx context.Context, _, _ string, payload []byte) error {
		cancel()
		return ctx.Err()
	}, 10)
	if n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled relay want n=0 context.Canceled, got n=%d err=%v", n, err)
	}
	for _, id := range []int64{1, 2} {
		evt := loadEvent(t, db, id)
		if evt.Status != StatusPending || evt.RetryCount != 0 || evt.LockedUntil != nil || evt.LockOwner != "" {
			t.Fatalf("event %d should be released without retry increment, got %+v", id, evt)
		}
	}
	// 取消释放后下一次正常 RelayOnce 可立即投递。
	n, err = store.RelayOnce(context.Background(), func(context.Context, string, string, []byte) error {
		return nil
	}, 10)
	if err != nil || n != 2 {
		t.Fatalf("relay after release want n=2 err=nil, got n=%d err=%v", n, err)
	}
}

// TestRelayConcurrencyPreservesPartitionOrder 验证并发 worker 下同一 partition_key 的事件仍按 id 顺序发布。
func TestRelayConcurrencyPreservesPartitionOrder(t *testing.T) {
	store, _ := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Lease: 30 * time.Second, Concurrency: 2})
	for i := int64(1); i <= 8; i++ {
		addTestEvent(t, store, i, fmt.Sprintf("player-%d", i%2))
	}
	var mu sync.Mutex
	lastSeq := map[string]int64{}
	n, err := store.RelayOnce(context.Background(), func(_ context.Context, _, key string, payload []byte) error {
		seq := int64(payload[len(payload)-2] - '0')
		mu.Lock()
		defer mu.Unlock()
		if prev, ok := lastSeq[key]; ok && seq <= prev {
			t.Errorf("partition %s out of order: prev=%d current=%d", key, prev, seq)
		}
		lastSeq[key] = seq
		return nil
	}, 10)
	if err != nil || n != 8 {
		t.Fatalf("concurrent relay want n=8 err=nil, got n=%d err=%v", n, err)
	}
}

// TestRelayLegacyModeCompatibility 验证配置回滚到 Legacy 单事务路径时仍能正常发布与失败退避。
func TestRelayLegacyModeCompatibility(t *testing.T) {
	store, db := newOutboxTestStore(t, RelayOptions{Owner: "inst-a", Legacy: true})
	addTestEvent(t, store, 1, "p1")

	n, err := store.RelayOnce(context.Background(), func(context.Context, string, string, []byte) error {
		return nil
	}, 10)
	if err != nil || n != 1 {
		t.Fatalf("legacy relay want n=1 err=nil, got n=%d err=%v", n, err)
	}
	evt := loadEvent(t, db, 1)
	if evt.Status != StatusPublished || evt.PublishedAt == nil {
		t.Fatalf("legacy relay should publish event, got %+v", evt)
	}

	addTestEvent(t, store, 2, "p2")
	n, err = store.RelayOnce(context.Background(), func(context.Context, string, string, []byte) error {
		return errors.New("boom")
	}, 10)
	if err != nil || n != 0 {
		t.Fatalf("legacy failure want n=0 err=nil, got n=%d err=%v", n, err)
	}
	evt = loadEvent(t, db, 2)
	if evt.RetryCount != 1 || evt.Status != StatusPending {
		t.Fatalf("legacy failure should increment retry, got %+v", evt)
	}
}
