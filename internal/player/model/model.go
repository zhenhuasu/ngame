// Package model 定义 player 服务的持久化模型。
package model

import "time"

// Player 是玩家资料。ID 与 account 服务的账号 ID 一致。
type Player struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:false"`
	AccountID int64     `gorm:"column:account_id"`
	Nickname  string    `gorm:"column:nickname;size:64"`
	Level     int32     `gorm:"column:level;default:1"`
	Exp       int64     `gorm:"column:exp;default:0"`
	Gold      int64     `gorm:"column:gold;default:0"`
	Diamond   int64     `gorm:"column:diamond;default:0"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (Player) TableName() string { return "player" }

// StageProgress 是玩家关卡进度。以 (player_id, stage_id) 作为复合主键。
type StageProgress struct {
	PlayerID  int64     `gorm:"primaryKey;autoIncrement:false"`
	StageID   int32     `gorm:"primaryKey;autoIncrement:false"`
	Stars     int32     `gorm:"column:stars"`
	BestTicks int32     `gorm:"column:best_ticks"` // 达成当前星级的最短 tick，0 表示未通关
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageProgress) TableName() string { return "stage_progress" }
