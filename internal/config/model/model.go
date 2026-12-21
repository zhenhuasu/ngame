// Package model 定义 config 服务的持久化模型。
package model

import "time"

// StageConfig 是关卡配置表，ConfigJSON 存 engine.Config 的 JSON。
type StageConfig struct {
	StageID    int32     `gorm:"primaryKey;autoIncrement:false"`
	Version    int32     `gorm:"column:version"`
	ConfigJSON string    `gorm:"column:config_json;type:text"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageConfig) TableName() string { return "stage_config" }
