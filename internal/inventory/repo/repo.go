// Package repo 提供 inventory 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/inventory/model"
)

// Repository 封装背包与防御塔表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.PlayerItem{}, &model.PlayerTower{})
}

// ListItems 查询玩家全部道具。
func (r *Repository) ListItems(ctx context.Context, playerID int64) ([]model.PlayerItem, error) {
	var items []model.PlayerItem
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).Order("item_id ASC").Find(&items).Error
	return items, err
}

// AddItem 增加道具数量，不存在则创建堆叠，返回最新数量。
// 使用数据库原子 upsert，避免并发发奖时读改写丢数量。
func (r *Repository) AddItem(ctx context.Context, playerID int64, itemID int32, count int64) (int64, error) {
	now := time.Now()
	row := model.PlayerItem{PlayerID: playerID, ItemID: itemID, Count: count, UpdatedAt: now}
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "player_id"}, {Name: "item_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"count":      gorm.Expr("`count` + ?", count),
			"updated_at": now,
		}),
	}).Create(&row).Error
	if err != nil {
		return 0, err
	}
	var cur model.PlayerItem
	if err := r.db.WithContext(ctx).
		Where("player_id = ? AND item_id = ?", playerID, itemID).
		First(&cur).Error; err != nil {
		return 0, err
	}
	return cur.Count, nil
}

// ConsumeItem 原子扣减道具，数量不足时返回 (false, 剩余数量, nil)。
func (r *Repository) ConsumeItem(ctx context.Context, playerID int64, itemID int32, count int64) (bool, int64, error) {
	res := r.db.WithContext(ctx).Model(&model.PlayerItem{}).
		Where("player_id = ? AND item_id = ? AND `count` >= ?", playerID, itemID, count).
		Updates(map[string]any{
			"count":      gorm.Expr("`count` - ?", count),
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, 0, res.Error
	}
	var cur model.PlayerItem
	err := r.db.WithContext(ctx).
		Where("player_id = ? AND item_id = ?", playerID, itemID).
		First(&cur).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	return res.RowsAffected > 0, cur.Count, nil
}

// ListTowers 查询玩家已解锁的防御塔。
func (r *Repository) ListTowers(ctx context.Context, playerID int64) ([]model.PlayerTower, error) {
	var towers []model.PlayerTower
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).Order("tower_id ASC").Find(&towers).Error
	return towers, err
}

// UnlockTower 解锁防御塔，已解锁时幂等返回当前等级。
func (r *Repository) UnlockTower(ctx context.Context, playerID int64, towerID int32) (int32, error) {
	var cur model.PlayerTower
	err := r.db.WithContext(ctx).
		Where("player_id = ? AND tower_id = ?", playerID, towerID).
		First(&cur).Error
	if err == nil {
		return cur.Level, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	row := model.PlayerTower{PlayerID: playerID, TowerID: towerID, Level: 1, UpdatedAt: time.Now()}
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		// 并发解锁可能触发主键冲突，此时回查即可
		if err2 := r.db.WithContext(ctx).
			Where("player_id = ? AND tower_id = ?", playerID, towerID).
			First(&cur).Error; err2 == nil {
			return cur.Level, nil
		}
		return 0, err
	}
	return row.Level, nil
}
