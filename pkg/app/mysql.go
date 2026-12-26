package app

import (
	"fmt"

	"gorm.io/gorm"

	"ngame/pkg/config"
	"ngame/pkg/mysql"
)

// OpenMySQL 打开服务主数据库，并在配置允许时执行迁移回调。
//
// Vitess/生产环境由 SQL 迁移管理 schema，只有本地或显式开启 auto_migrate 时才回调；
// 返回 error 保留 open/migrate 的区别，方便入口按原方式 Fatal 退出。
func OpenMySQL(cfg config.MySQLConfig, migrate func(*gorm.DB) error) (*gorm.DB, error) {
	db, err := mysql.Open(cfg)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	if cfg.AutoMigrateEnabled() && migrate != nil {
		if err := migrate(db); err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return db, nil
}

// OpenDualMySQL 打开主库与可选的 global keyspace 连接。
//
// globalDSN 为空时复用主库连接，兼容本地单库部署；非空时按主库连接池参数单独打开。
// 迁移回调只在开启自动迁移时调用一次，由 mail 同时迁移玩家分片表与 global 表。
func OpenDualMySQL(cfg config.MySQLConfig, globalDSN string, migrate func(primary, global *gorm.DB) error) (*gorm.DB, *gorm.DB, error) {
	primary, err := mysql.Open(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("open mysql: %w", err)
	}
	global := primary
	if globalDSN != "" {
		gcfg := config.MySQLConfig{
			DSN:         globalDSN,
			MaxOpen:     cfg.MaxOpen,
			MaxIdle:     cfg.MaxIdle,
			MaxLifetime: cfg.MaxLifetime,
		}
		global, err = mysql.Open(gcfg)
		if err != nil {
			return nil, nil, fmt.Errorf("open global mysql: %w", err)
		}
	}
	if cfg.AutoMigrateEnabled() && migrate != nil {
		if err := migrate(primary, global); err != nil {
			return nil, nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return primary, global, nil
}
