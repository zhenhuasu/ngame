// Package repo 提供 battle 服务的数据访问。
package repo

import (
	"context"

	"gorm.io/gorm"

	"ngame/internal/battle/model"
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
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.BattleRecord{}, &model.RiskEvent{})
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
