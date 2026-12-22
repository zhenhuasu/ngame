// Package model 定义 config 服务的持久化模型。
package model

import "time"

// StageConfig 是关卡配置表，ConfigJSON 存 engine.Config 的 JSON。
// 该表保存每个关卡的最新版本，用于快速下发当前配置。
type StageConfig struct {
	StageID    int32     `gorm:"primaryKey;autoIncrement:false"`
	Version    int32     `gorm:"column:version"`
	ConfigJSON string    `gorm:"column:config_json;type:text"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageConfig) TableName() string { return "stage_config" }

// StageConfigVersion 保存关卡配置的历史版本快照。
//
// 战斗开局会锁定配置版本，结算时按该版本重放；如果配置热更新后只保留最新版本，
// 老战斗将无法复现权威结果。因此每次配置写入都保留一份不可变版本记录。
type StageConfigVersion struct {
	StageID    int32     `gorm:"primaryKey;autoIncrement:false"`
	Version    int32     `gorm:"primaryKey;autoIncrement:false"`
	ConfigJSON string    `gorm:"column:config_json;type:text"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageConfigVersion) TableName() string { return "stage_config_version" }
