// Package model 定义 mail 服务的持久化模型。
package model

import "time"

// 邮件领取状态机。
//
// 金币入账后不可回滚，因此领取流程拆成可重试的多步状态：
// unclaimed → claiming → gold_granted → completed。
// 中途失败时保持当前状态，玩家重试会继续推进；每一步的下游发放都带幂等键，
// 即使状态回退或重复执行也不会重复发奖。
const (
	MailUnclaimed   = "unclaimed"
	MailClaiming    = "claiming"
	MailGoldGranted = "gold_granted"
	MailCompleted   = "completed"
)

// Mail 是邮件内容本体，发放给玩家后通过 player_mail 关联已读/已领状态。
// 把邮件内容与玩家状态拆表，便于后续扩展全服邮件（一封 mail 关联多个 player_mail）。
type Mail struct {
	ID        int64  `gorm:"primaryKey;autoIncrement:true"`
	Title     string `gorm:"column:title;size:128"`
	Content   string `gorm:"column:content;type:text"`
	Gold      int64  `gorm:"column:gold"`
	Diamond   int64  `gorm:"column:diamond"`
	ItemID    int32  `gorm:"column:item_id"`
	ItemCount int64  `gorm:"column:item_count"`
	ExpireAt  int64  `gorm:"column:expire_at"` // Unix 秒，0 表示永不过期
	// BizID 是发件幂等键（如 payment:<order_id>）。使用指针以允许为空：
	// MySQL 唯一索引允许多个 NULL，但只允许一个空字符串，普通系统邮件会互相冲突。
	BizID     *string   `gorm:"column:biz_id;size:128;uniqueIndex:idx_mail_biz"`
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
	Status    string    `gorm:"column:status;size:16;index"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (PlayerMail) TableName() string { return "player_mail" }
