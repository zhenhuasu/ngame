// Package repo 提供 config 服务的数据访问。
package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"

	"ngame/engine"
	"ngame/internal/config/model"
)

// Repository 封装关卡配置表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.StageConfig{})
}

// SeedDefault 在表为空时写入引擎内置示例关卡，便于本地骨架冒烟。
func (r *Repository) SeedDefault(ctx context.Context) error {
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.StageConfig{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	cfg := engine.DefaultStage()
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return r.db.WithContext(ctx).Create(&model.StageConfig{
		StageID:    cfg.StageID,
		Version:    int32(cfg.Version),
		ConfigJSON: string(b),
	}).Error
}

// ListAll 返回全部关卡配置。
func (r *Repository) ListAll(ctx context.Context) ([]model.StageConfig, error) {
	var rows []model.StageConfig
	if err := r.db.WithContext(ctx).Order("stage_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
