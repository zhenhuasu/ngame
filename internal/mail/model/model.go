// Package model 定义 mail 服务的持久化模型。
package model

import "time"

// Mail 是邮件内容本体，发放给玩家后通过 player_mail 关联已读/已领状态。
// 把邮件内容与玩家状态拆表，便于后续扩展全服邮件（一封 mail 关联多个 player_mail）。
type Mail struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	Title     string    `gorm:"column:title;size:128"`
	Content   string    `gorm:"column:content;type:text"`
	Gold      int64     `gorm:"column:gold"`
	Diamond   int64     `gorm:"column:diamond"`
	ItemID    int32     `gorm:"column:item_id"`
	ItemCount int64     `gorm:"column:item_count"`
	ExpireAt  int64     `gorm:"column:expire_at"` // Unix 秒，0 表示永不过期
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (Mail) TableName() string { return "mail" }

// PlayerMail 是玩家与邮件的关联及状态。
type PlayerMail struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	MailID    int64     `gorm:"column:mail_id;uniqueIndex:idx_player_mail"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_player_mail;index"`
	Read      bool      `gorm:"column:is_read"`
	Claimed   bool      `gorm:"column:claimed"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (PlayerMail) TableName() string { return "player_mail" }
