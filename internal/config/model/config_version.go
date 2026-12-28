package model

import "time"

// ConfigVersion 保存非关卡类运营配置的历史版本快照（global keyspace）。
//
// 关卡配置继续复用 stage_config_version 以兼容战斗重放；其余配置统一使用本表，
// 发布与回滚都追加新版本，保证任意历史版本可查、可回滚。
type ConfigVersion struct {
	ConfigType  string    `gorm:"column:config_type;primaryKey;size:32"`
	ConfigKey   string    `gorm:"column:config_key;primaryKey;size:64"`
	Version     int32     `gorm:"column:version;primaryKey;autoIncrement:false"`
	ContentJSON string    `gorm:"column:content_json;type:mediumtext"`
	Operator    string    `gorm:"column:operator;size:64"`
	ApprovalID  string    `gorm:"column:approval_id;size:64"`
	Reason      string    `gorm:"column:reason;size:255"`
	CreatedAt   time.Time `gorm:"column:created_at"`
}

// TableName 指定配置版本表名。
func (ConfigVersion) TableName() string { return "config_version" }

// ConfigRelease 是配置发布/回滚流水，同时作为多副本配置热刷新的增量信号。
type ConfigRelease struct {
	ID          int64     `gorm:"primaryKey;autoIncrement:true"`
	ConfigType  string    `gorm:"column:config_type;size:32"`
	ConfigKey   string    `gorm:"column:config_key;size:64"`
	Action      string    `gorm:"column:action;size:16"`
	FromVersion int32     `gorm:"column:from_version"`
	ToVersion   int32     `gorm:"column:to_version"`
	Operator    string    `gorm:"column:operator;size:64"`
	ApprovalID  string    `gorm:"column:approval_id;size:64"`
	Reason      string    `gorm:"column:reason;size:255"`
	RequestID   string    `gorm:"column:request_id;size:64"`
	CreatedAt   time.Time `gorm:"column:created_at;index:idx_config_release_created_at"`
}

// TableName 指定配置发布流水表名。
func (ConfigRelease) TableName() string { return "config_release" }
