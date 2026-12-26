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
	ID    int64  `gorm:"primaryKey;autoIncrement:true"`
	Title string `gorm:"column:title;size:128"`
	// PlayerID 是邮件归属玩家，同时作为 Vitess 分片键；该字段非零时邮件与玩家落同一分片，
	// 使 player_mail 关联查询/发件幂等都可单分片完成。
	PlayerID  int64  `gorm:"column:player_id;index;uniqueIndex:idx_mail_biz,priority:1"`
	Content   string `gorm:"column:content;type:text"`
	Gold      int64  `gorm:"column:gold"`
	Diamond   int64  `gorm:"column:diamond"`
	ItemID    int32  `gorm:"column:item_id"`
	ItemCount int64  `gorm:"column:item_count"`
	ExpireAt  int64  `gorm:"column:expire_at"` // Unix 秒，0 表示永不过期
	// BizID 是发件幂等键（如 payment:<order_id>）。使用指针以允许为空：
	// MySQL 唯一索引允许多个 NULL，但只允许一个空字符串，普通系统邮件会互相冲突。
	// 唯一约束为 (player_id, biz_id)，同一玩家的业务事件只发一封邮件。
	BizID     *string   `gorm:"column:biz_id;size:128;uniqueIndex:idx_mail_biz,priority:2"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (Mail) TableName() string { return "mail" }

// PlayerMail 是玩家与邮件的关联及状态。
type PlayerMail struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	MailID    int64     `gorm:"column:mail_id;uniqueIndex:idx_player_mail,priority:2"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_player_mail,priority:1;index"`
	Read      bool      `gorm:"column:is_read"`
	Claimed   bool      `gorm:"column:claimed"`
	Status    string    `gorm:"column:status;size:16;index"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (PlayerMail) TableName() string { return "player_mail" }

// 全服邮件与公告状态。
const (
	GlobalMailActive = "active"
	GlobalMailClosed = "closed"

	GlobalClaimUnclaimed = "unclaimed"
	GlobalClaimClaiming  = "claiming"
	GlobalClaimCompleted = "completed"

	AnnouncementActive = "active"
	AnnouncementClosed = "closed"
)

// GlobalMail 是全服邮件内容本体（global keyspace）。
//
// 全服邮件不逐玩家 fan-out：读取时按 Region/时间窗口过滤并与个人邮件合并，
// 领取状态懒写入 player_sharded 的 global_mail_claim。
type GlobalMail struct {
	// ID 使用雪花 ID，避免与个人 mail 表的自增 ID 冲突（两类邮件共用 /mails/:id 接口）。
	ID           int64     `gorm:"primaryKey;autoIncrement:false"`
	Title        string    `gorm:"column:title;size:128"`
	Content      string    `gorm:"column:content;type:text"`
	RewardJSON   string    `gorm:"column:reward_json;type:text"`
	StartAt      int64     `gorm:"column:start_at;index"` // Unix 秒，0 表示立即生效
	ExpireAt     int64     `gorm:"column:expire_at"`      // Unix 秒，0 表示永不过期
	TargetRegion string    `gorm:"column:target_region;size:64"`
	Status       string    `gorm:"column:status;size:16;index"`
	CreatedAt    time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (GlobalMail) TableName() string { return "global_mail" }

// GlobalMailClaim 是玩家对全服邮件的已读/领取状态（player_sharded）。
//
// 以 (player_id, global_mail_id) 作为复合主键，既满足 Vitess 单玩家分片路由，
// 也作为懒创建与领取幂等的唯一键。
type GlobalMailClaim struct {
	PlayerID     int64     `gorm:"primaryKey;autoIncrement:false"`
	GlobalMailID int64     `gorm:"primaryKey;autoIncrement:false"`
	Read         bool      `gorm:"column:is_read"`
	Status       string    `gorm:"column:status;size:16"`
	ClaimedAt    int64     `gorm:"column:claimed_at"` // 领取完成时间 Unix 秒，0 表示未领取
	UpdatedAt    time.Time `gorm:"column:updated_at"`
	CreatedAt    time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (GlobalMailClaim) TableName() string { return "global_mail_claim" }

// Announcement 是运营公告（global keyspace），公开接口按渠道与起止时间过滤。
type Announcement struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:false"`
	Title     string    `gorm:"column:title;size:128"`
	Content   string    `gorm:"column:content;type:text"`
	StartAt   int64     `gorm:"column:start_at;index"`
	EndAt     int64     `gorm:"column:end_at"`
	Pinned    bool      `gorm:"column:pinned"`
	Channel   string    `gorm:"column:channel;size:32;index"`
	SortOrder int32     `gorm:"column:sort_order"`
	Status    string    `gorm:"column:status;size:16;index"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (Announcement) TableName() string { return "announcement" }
