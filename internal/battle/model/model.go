// Package model 定义 battle 服务的持久化模型。
package model

import "time"

// BattleRecord 记录每场战斗的校验结果与操作序列，用于留痕与风控分析。
type BattleRecord struct {
	ID       int64  `gorm:"primaryKey;autoIncrement:false"`
	BattleID string `gorm:"column:battle_id;size:64;uniqueIndex:idx_battle_player,priority:2"`
	// 唯一约束改为 (player_id, battle_id)，与 Vitess 按 player_id 分片对齐；
	// 同时按玩家/关卡+时间建复合索引支撑后台回放查询。
	PlayerID      int64     `gorm:"column:player_id;uniqueIndex:idx_battle_player,priority:1;index:idx_battle_player_created,priority:1"`
	StageID       int32     `gorm:"column:stage_id;index:idx_battle_stage_created,priority:1"`
	EngineVersion int32     `gorm:"column:engine_version;not null;default:1"`
	Seed          uint64    `gorm:"column:seed"`
	ActionsJSON   string    `gorm:"column:actions_json;type:text"`
	ResultJSON    string    `gorm:"column:result_json;type:text"`
	Verified      bool      `gorm:"column:verified"`
	VerifyMode    string    `gorm:"column:verify_mode;size:16"`                                                                                   // 本次采用的校验模式
	CreatedAt     time.Time `gorm:"column:created_at;index;index:idx_battle_player_created,priority:2;index:idx_battle_stage_created,priority:2"` // 单列索引支撑 retention 分批清理
}

// TableName 指定表名。
func (BattleRecord) TableName() string { return "battle_record" }

// RiskEvent 是风控事件留痕，记录作弊/异常行为供运营与风控分析。
type RiskEvent struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:false"`
	EventType string    `gorm:"column:event_type;size:32;index;index:idx_risk_type_created,priority:1"`
	PlayerID  int64     `gorm:"column:player_id;index;index:idx_risk_player_created,priority:1"`
	BattleID  string    `gorm:"column:battle_id;size:64;index"`
	Severity  string    `gorm:"column:severity;size:16"`
	Detail    string    `gorm:"column:detail;type:text"`
	CreatedAt time.Time `gorm:"column:created_at;index;index:idx_risk_player_created,priority:2;index:idx_risk_type_created,priority:2"`
}

// TableName 指定表名。
func (RiskEvent) TableName() string { return "risk_event" }
