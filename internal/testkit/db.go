// Package testkit 提供各服务单测共享的测试基础设施：SQLite GORM 初始化、
// 可控时钟与内存版 Redis（含常用 Lua 脚本语义）。
//
// 该包只被 *_test.go 引用，不进入生产二进制；统一封装可避免各服务重复维护
// open/migrate/cleanup 样板，也便于后续替换底层实现。
package testkit

import (
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/plugin/dbresolver"
)

// OpenSQLite 在 t.TempDir 下创建独立 SQLite 文件并返回静默日志的 GORM DB。
//
// 使用文件库而非 :memory: 是为了兼容事务/多连接及 dbresolver 测试；
// 测试结束时通过 t.Cleanup 关闭底层连接避免句柄泄漏。
func OpenSQLite(t testing.TB, name string) *gorm.DB {
	t.Helper()
	if name == "" {
		name = "test.db"
	}
	return openSQLiteAt(t, filepath.Join(t.TempDir(), name))
}

// openSQLiteAt 按指定文件路径打开静默日志 SQLite 库并注册关闭清理。
func openSQLiteAt(t testing.TB, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	return db
}

// Migrate 对给定模型执行 AutoMigrate，失败时终止当前测试。
func Migrate(t testing.TB, db *gorm.DB, models ...any) {
	t.Helper()
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
}

// SQLiteReplica 是本地模拟 MySQL 读写分离的一组句柄：
//   - Primary：主库连接，用于迁移、写入与制造“写后立即读”的数据；
//   - Replica：从库连接，用于迁移与预置主从延迟期间的旧数据；
//   - Resolved：配置 dbresolver 后的连接，普通 SELECT 走 Replica，带 Write 子句走 Primary。
type SQLiteReplica struct {
	Primary  *gorm.DB
	Replica  *gorm.DB
	Resolved *gorm.DB
}

// OpenSQLiteWithReplica 创建主库/从库两份 SQLite 文件及带随机路由的 dbresolver 连接。
//
// 测试流程通常是：在 Primary 与 Replica 上执行相同迁移与初始数据，然后只更新 Primary
// 模拟尚未同步的从库，最后验证仓储敏感读方法通过 mysql.Primary 返回主库最新值。
func OpenSQLiteWithReplica(t testing.TB, name string) *SQLiteReplica {
	t.Helper()
	if name == "" {
		name = "replica"
	}
	dir := t.TempDir()
	primaryPath := filepath.Join(dir, name+"_primary.db")
	replicaPath := filepath.Join(dir, name+"_replica.db")
	primary := openSQLiteAt(t, primaryPath)
	replica := openSQLiteAt(t, replicaPath)
	resolved := openSQLiteAt(t, primaryPath)

	resolver := dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{sqlite.Open(replicaPath)},
		Policy:   dbresolver.RandomPolicy{},
	})
	if err := resolved.Use(resolver); err != nil {
		t.Fatalf("use dbresolver: %v", err)
	}
	return &SQLiteReplica{Primary: primary, Replica: replica, Resolved: resolved}
}
