// Package model 定义 inventory 服务的持久化模型。
package model

import "time"

// PlayerItem 是玩家背包中的道具堆叠，以 (player_id, item_id) 为复合主键。
type PlayerItem struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	ItemID    int32     `gorm:"column:item_id;primaryKey;autoIncrement:false"`
	Count     int64     `gorm:"column:count"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerItem) TableName() string { return "player_item" }

// PlayerTower 是玩家已解锁的防御塔，level=1 表示仅解锁未升级。
type PlayerTower struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	TowerID   int32     `gorm:"column:tower_id;primaryKey;autoIncrement:false"`
	Level     int32     `gorm:"column:level;default:1"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerTower) TableName() string { return "player_tower" }

// InventoryLedger 是道具发放流水，用于下游重试/消息重投时的幂等去重。
//
// (player_id, biz_id) 唯一：同一封邮件、同一笔订单重复发放道具只会成功一次。
type InventoryLedger struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_inventory_biz"`
	BizID     string    `gorm:"column:biz_id;size:128;uniqueIndex:idx_inventory_biz"`
	ItemID    int32     `gorm:"column:item_id"`
	Count     int64     `gorm:"column:count"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (InventoryLedger) TableName() string { return "inventory_ledger" }
