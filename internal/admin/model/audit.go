// Package model 定义 admin 服务的审计持久化模型与跨服务只读查询模型。
package model

import "time"

// AuditLog 是管理端审计日志（global keyspace，只追加不更新）。
//
// 写操作即使业务失败也记录 result=failed 与错误摘要，便于事后追责与排查；
// params_json 已经过脱敏与截断，绝不保存 admin token 明文。
type AuditLog struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	Action       string    `gorm:"column:action;size:64;not null;index:idx_admin_audit_action,priority:1"`
	TargetType   string    `gorm:"column:target_type;size:32;not null;default:'';index:idx_admin_audit_target,priority:1"`
	TargetID     int64     `gorm:"column:target_id;not null;default:0;index:idx_admin_audit_target,priority:2"`
	Operator     string    `gorm:"column:operator;size:64;not null;default:''"`
	OperatorID   int64     `gorm:"column:operator_id;not null;default:0"`
	ApprovalID   string    `gorm:"column:approval_id;size:64;not null;default:''"`
	ParamsJSON   string    `gorm:"column:params_json;type:text"`
	Result       string    `gorm:"column:result;size:16;not null;default:'success'"`
	ErrorMessage string    `gorm:"column:error_message;size:255;not null;default:''"`
	ClientIP     string    `gorm:"column:client_ip;size:64;not null;default:''"`
	RequestID    string    `gorm:"column:request_id;size:64;not null;default:''"`
	CreatedAt    time.Time `gorm:"column:created_at;index:idx_admin_audit_created_at"`
}

// TableName 指定审计表名。
func (AuditLog) TableName() string { return "admin_audit_log" }
