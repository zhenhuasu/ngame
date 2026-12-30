// Package repo 提供 social 服务的数据访问。
//
// 所有社交业务表位于 global keyspace，服务启动时通过 mysql.global_dsn 建立连接；
// 本地单库未配置 global_dsn 时复用主连接。这里不跨库 join wallet 表，
// 体力入账统一通过 wallet gRPC 幂等完成，保持强一致账本边界。
package repo

import (
	"gorm.io/gorm"

	"ngame/internal/social/model"
)

// Repository 封装社交业务表的读写。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// DB 暴露底层连接，供服务层需要多表原子更新时显式开启事务。
func (r *Repository) DB() *gorm.DB {
	return r.db
}

// AutoMigrate 自动迁移全部社交表。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.FriendRelation{},
		&model.FriendRequest{},
		&model.FriendBlacklist{},
		&model.FriendGift{},
		&model.Guild{},
		&model.GuildMember{},
		&model.GuildApplication{},
		&model.GuildDonation{},
		&model.ChatMessage{},
		&model.ChatReport{},
		&model.BossInstance{},
		&model.BossDamage{},
		&model.BossChallenge{},
		&model.BossReward{},
		&model.AssistUsage{},
	)
}
