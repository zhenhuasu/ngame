// Package mysql 负责初始化 gorm 数据库连接与连接池。
package mysql

import (
	"time"

	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"

	"ngame/pkg/config"
)

// Open 建立数据库连接并配置连接池。
//
// 当配置了 ReadDSN 时通过 gorm dbresolver 注册只读副本：
// 普通 SELECT 走副本，事务与写操作仍走主库，避免高并发读打满主库。
// 注意：dbresolver 默认只对非事务读做路由；需要强一致读（如金币余额）时
// 应使用 dbresolver.Write 或直接查询主库。
func Open(cfg config.MySQLConfig) (*gorm.DB, error) {
	db, err := gorm.Open(gormmysql.Open(cfg.DSN), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	applyPool(sqlDB, cfg)

	if cfg.ReadDSN != "" {
		resolver := dbresolver.Register(dbresolver.Config{
			Replicas: []gorm.Dialector{gormmysql.Open(cfg.ReadDSN)},
			// 多副本场景随机选择，避免单个副本热点
			Policy: dbresolver.RandomPolicy{},
		})
		if cfg.MaxOpen > 0 {
			resolver.SetMaxOpenConns(cfg.MaxOpen)
		}
		if cfg.MaxIdle > 0 {
			resolver.SetMaxIdleConns(cfg.MaxIdle)
		}
		if cfg.MaxLifetime > 0 {
			resolver.SetConnMaxLifetime(time.Duration(cfg.MaxLifetime) * time.Second)
		}
		if cfg.ConnMaxIdleTimeSeconds > 0 {
			resolver.SetConnMaxIdleTime(time.Duration(cfg.ConnMaxIdleTimeSeconds) * time.Second)
		}
		if err := db.Use(resolver); err != nil {
			return nil, err
		}
	}
	return db, nil
}

// applyPool 把连接池配置应用到 sql.DB，避免默认无限连接打爆 MySQL。
func applyPool(sqlDB interface {
	SetMaxOpenConns(int)
	SetMaxIdleConns(int)
	SetConnMaxLifetime(time.Duration)
	SetConnMaxIdleTime(time.Duration)
}, cfg config.MySQLConfig) {
	if cfg.MaxOpen > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpen)
	}
	if cfg.MaxIdle > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdle)
	}
	if cfg.MaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(time.Duration(cfg.MaxLifetime) * time.Second)
	}
	if cfg.ConnMaxIdleTimeSeconds > 0 {
		sqlDB.SetConnMaxIdleTime(time.Duration(cfg.ConnMaxIdleTimeSeconds) * time.Second)
	}
}
