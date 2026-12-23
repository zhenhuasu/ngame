// Package repo 提供 battle 服务的数据访问。
package repo

import (
	"context"

	"gorm.io/gorm"

	"ngame/internal/battle/model"
	"ngame/pkg/mysql"
)

// Repository 封装战斗记录表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
//
// 旧本地库的 battle_record 唯一索引只包含 battle_id（idx_battle_record_battle_id），
// 不符合 Vitess 按 player_id 分片后的唯一性模型；迁移时删除该旧索引，
// 并确保 (player_id, battle_id) 唯一索引存在。
func (r *Repository) AutoMigrate() error {
	if err := r.db.AutoMigrate(&model.BattleRecord{}, &model.RiskEvent{}); err != nil {
		return err
	}
	if err := mysql.DropIndexIfExists(r.db, "battle_record", "idx_battle_record_battle_id"); err != nil {
		return err
	}
	return mysql.EnsureIndex(r.db, "battle_record", "idx_battle_player",
		[]string{"player_id", "battle_id"},
		"CREATE UNIQUE INDEX idx_battle_player ON battle_record (player_id, battle_id)")
}

// Create 写入一条战斗记录。
func (r *Repository) Create(ctx context.Context, rec *model.BattleRecord) error {
	return r.db.WithContext(ctx).Create(rec).Error
}

// CreateRiskEvent 写入一条风控事件。
func (r *Repository) CreateRiskEvent(ctx context.Context, evt *model.RiskEvent) error {
	return r.db.WithContext(ctx).Create(evt).Error
}

// ListRiskEvents 按创建时间倒序查询风控事件，playerID>0 时按玩家过滤。
func (r *Repository) ListRiskEvents(ctx context.Context, playerID int64, limit int) ([]model.RiskEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	q := r.db.WithContext(ctx).Model(&model.RiskEvent{})
	if playerID > 0 {
		q = q.Where("player_id = ?", playerID)
	}
	var list []model.RiskEvent
	err := q.Order("created_at DESC").Limit(limit).Find(&list).Error
	return list, err
}
