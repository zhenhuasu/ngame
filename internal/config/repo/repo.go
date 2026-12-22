// Package repo 提供 config 服务的数据访问。
package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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
	return r.db.AutoMigrate(&model.StageConfig{}, &model.StageConfigVersion{})
}

// SeedDefault 在表为空时写入引擎内置示例关卡，便于本地骨架冒烟；
// 同时把当前所有配置回填到版本快照表，兼容升级前已存在的数据库。
func (r *Repository) SeedDefault(ctx context.Context) error {
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.StageConfig{}).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		cfg := engine.DefaultStage()
		b, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		now := time.Now()
		row := &model.StageConfig{
			StageID:    cfg.StageID,
			Version:    int32(cfg.Version),
			ConfigJSON: string(b),
			UpdatedAt:  now,
		}
		if err := r.db.WithContext(ctx).Create(row).Error; err != nil {
			return err
		}
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.StageConfigVersion{
				StageID:    row.StageID,
				Version:    row.Version,
				ConfigJSON: row.ConfigJSON,
				UpdatedAt:  now,
			}).Error; err != nil {
			return err
		}
		return nil
	}

	// 回填历史缺失的版本快照
	var rows []model.StageConfig
	if err := r.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		ver := &model.StageConfigVersion{
			StageID:    row.StageID,
			Version:    row.Version,
			ConfigJSON: row.ConfigJSON,
			UpdatedAt:  row.UpdatedAt,
		}
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(ver).Error; err != nil {
			return err
		}
	}
	return nil
}

// ListAll 返回全部关卡配置的最新版本。
func (r *Repository) ListAll(ctx context.Context) ([]model.StageConfig, error) {
	var rows []model.StageConfig
	if err := r.db.WithContext(ctx).Order("stage_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListVersions 返回全部关卡配置的历史版本快照。
func (r *Repository) ListVersions(ctx context.Context) ([]model.StageConfigVersion, error) {
	var rows []model.StageConfigVersion
	if err := r.db.WithContext(ctx).Order("stage_id ASC, version ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
