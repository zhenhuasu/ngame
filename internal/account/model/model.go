// Package model 定义 account 服务的持久化模型。
package model

import "time"

// Account 是账号实体。
//
// DeviceID 与 Username 使用指针：游客账号没有用户名、账号账号没有设备号，
// 需要以 NULL 存储以避免唯一索引把多个空字符串判为冲突。
type Account struct {
	ID           int64   `gorm:"primaryKey;autoIncrement:false"`
	DeviceID     *string `gorm:"column:device_id;size:64;uniqueIndex"`
	Username     *string `gorm:"column:username;size:64;uniqueIndex"`
	PasswordHash string  `gorm:"column:password_hash;size:128"`
	Status       int8    `gorm:"column:status;default:0"` // 0 正常 / 1 封禁
	// SessionVersion 是会话版本；登出递增后，此前签发的 JWT 全部失效。
	// 封禁状态由 status 在登录与网关会话校验中单独判断；旧库升级默认 1，
	// JWT 缺省 sv 也按 1 处理，保持灰度兼容。
	SessionVersion int64 `gorm:"column:session_version;not null;default:1"`
	// MuteUntil 是禁言截止 Unix 秒，0 表示未禁言；聊天功能上线后由服务端按当前时间判断。
	MuteUntil int64     `gorm:"column:mute_until;not null;default:0"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (Account) TableName() string { return "account" }
