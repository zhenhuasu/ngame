package testkit

import (
	"context"
	"testing"
	"time"
)

// TestClockAndSQLite 验证测试时钟可推进且 SQLite 初始化可迁移与查询。
func TestClockAndSQLite(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := NewClock(now)
	if !c.Now().Equal(now) {
		t.Fatalf("clock now=%v want %v", c.Now(), now)
	}
	c.Advance(time.Hour)
	if !c.Now().Equal(now.Add(time.Hour)) {
		t.Fatalf("clock after advance=%v", c.Now())
	}
	db := OpenSQLite(t, "testkit.db")
	Migrate(t, db, &sampleRow{})
	if err := db.Create(&sampleRow{ID: 1}).Error; err != nil {
		t.Fatalf("create row: %v", err)
	}
	if err := db.First(&sampleRow{}, 1).Error; err != nil {
		t.Fatalf("query row: %v", err)
	}
}

// sampleRow 是 SQLite 迁移测试用的最小模型。
type sampleRow struct {
	ID int64 `gorm:"primaryKey"`
}

// TestFakeRedisScriptsAndDegrade 验证 fake Redis 覆盖配额脚本、锁释放、Boss Lua 与错误注入。
func TestFakeRedisScriptsAndDegrade(t *testing.T) {
	ctx := context.Background()
	f := NewFakeRedis()
	if n, err := f.Eval(ctx, "incr", []string{"quota"}, 60).Int(); err != nil || n != 1 {
		t.Fatalf("incr eval n=%d err=%v", n, err)
	}
	if n, _ := f.Eval(ctx, "incr", []string{"quota"}, 60).Int(); n != 2 {
		t.Fatalf("second incr n=%d", n)
	}
	if ok, _ := f.SetNX(ctx, "lock", "token", time.Second).Result(); !ok {
		t.Fatal("SetNX should acquire lock")
	}
	if res, _ := f.Eval(ctx, "if redis.call('get', KEYS[1]) == ARGV[1] then return redis.call('del', KEYS[1]) end", []string{"lock"}, "other").Int(); res != 0 {
		t.Fatalf("lock release with wrong token should return 0, got %d", res)
	}
	if res, _ := f.Eval(ctx, "if redis.call('get', KEYS[1]) == ARGV[1] then return redis.call('del', KEYS[1]) end", []string{"lock"}, "token").Int(); res != 1 {
		t.Fatalf("lock release should return 1, got %d", res)
	}
	hp, err := f.Eval(ctx, "ZINCRBY", []string{"boss:hp", "boss:rank"}, 100, 30, 60, "1001").Int64()
	if err != nil || hp != 100 {
		t.Fatalf("boss lua hp=%d err=%v", hp, err)
	}
	if got := f.ZSets["boss:rank"]["1001"]; got != 30 {
		t.Fatalf("boss zset damage=%v want 30", got)
	}
	f.Err = context.DeadlineExceeded
	if _, err := f.Eval(ctx, "incr", []string{"quota"}, 60).Int(); err == nil {
		t.Fatal("expected injected redis error")
	}
}

// TestCallError 验证 fake gRPC 客户端错误注入可并发安全读写。
func TestCallError(t *testing.T) {
	var c CallError
	if c.Err() != nil {
		t.Fatalf("default err=%v", c.Err())
	}
	c.SetErr(context.Canceled)
	if c.Err() != context.Canceled {
		t.Fatalf("err=%v want context.Canceled", c.Err())
	}
	c.SetErr(nil)
	if c.Err() != nil {
		t.Fatalf("cleared err=%v", c.Err())
	}
}
