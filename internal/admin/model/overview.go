package model

import "time"

// 以下结构只用于 admin 服务跨库只读查询总览，字段与现有表结构对应；
// 不复用各业务服务模型，避免管理端查询需求反向绑定领域模型。

// AccountRead 是 global.account 的只读投影，不读取密码哈希与设备号等敏感字段。
type AccountRead struct {
	ID             int64 `gorm:"column:id"`
	Status         int8  `gorm:"column:status"`
	SessionVersion int64 `gorm:"column:session_version"`
	MuteUntil      int64 `gorm:"column:mute_until"`
}

// TableName 指定表名。
func (AccountRead) TableName() string { return "account" }

// PlayerRead 是 player 表资料投影。
type PlayerRead struct {
	ID        int64     `gorm:"column:id"`
	Nickname  string    `gorm:"column:nickname"`
	Avatar    string    `gorm:"column:avatar"`
	Level     int32     `gorm:"column:level"`
	Exp       int64     `gorm:"column:exp"`
	Gold      int64     `gorm:"column:gold"`
	Diamond   int64     `gorm:"column:diamond"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerRead) TableName() string { return "player" }

// StageProgressRead 是玩家关卡进度投影。
type StageProgressRead struct {
	PlayerID  int64     `gorm:"column:player_id"`
	StageID   int32     `gorm:"column:stage_id"`
	Stars     int32     `gorm:"column:stars"`
	BestTicks int32     `gorm:"column:best_ticks"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageProgressRead) TableName() string { return "stage_progress" }

// RewardClaimRead 是关卡奖励领取记录投影。
type RewardClaimRead struct {
	ID        int64     `gorm:"column:id"`
	PlayerID  int64     `gorm:"column:player_id"`
	StageID   int32     `gorm:"column:stage_id"`
	ClaimType string    `gorm:"column:claim_type"`
	BizID     string    `gorm:"column:biz_id"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (RewardClaimRead) TableName() string { return "stage_reward_claim" }

// PlayerItemRead 是玩家背包道具堆叠投影。
type PlayerItemRead struct {
	PlayerID int64 `gorm:"column:player_id"`
	ItemID   int32 `gorm:"column:item_id"`
	Count    int64 `gorm:"column:count"`
}

// TableName 指定表名。
func (PlayerItemRead) TableName() string { return "player_item" }

// PlayerTowerRead 是玩家防御塔等级投影。
type PlayerTowerRead struct {
	PlayerID int64 `gorm:"column:player_id"`
	TowerID  int32 `gorm:"column:tower_id"`
	Level    int32 `gorm:"column:level"`
}

// TableName 指定表名。
func (PlayerTowerRead) TableName() string { return "player_tower" }

// LedgerRead 是金币/钻石账本流水投影，两张表结构一致可共用。
type LedgerRead struct {
	ID           int64     `gorm:"column:id"`
	PlayerID     int64     `gorm:"column:player_id"`
	BizType      string    `gorm:"column:biz_type"`
	BizID        string    `gorm:"column:biz_id"`
	Amount       int64     `gorm:"column:amount"`
	BalanceAfter int64     `gorm:"column:balance_after"`
	CreatedAt    time.Time `gorm:"column:created_at"`
}

// MailRead 是个人邮件与玩家邮件状态联查投影。
type MailRead struct {
	ID        int64     `gorm:"column:id"`
	PlayerID  int64     `gorm:"column:player_id"`
	Title     string    `gorm:"column:title"`
	Gold      int64     `gorm:"column:gold"`
	Diamond   int64     `gorm:"column:diamond"`
	ItemID    int32     `gorm:"column:item_id"`
	ItemCount int64     `gorm:"column:item_count"`
	ExpireAt  int64     `gorm:"column:expire_at"`
	Read      bool      `gorm:"column:is_read"`
	Claimed   bool      `gorm:"column:claimed"`
	Status    string    `gorm:"column:status"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名；实际查询通过联查 player_mail 注入已读/领取状态。
func (MailRead) TableName() string { return "mail" }

// GlobalMailClaimRead 是玩家全服邮件领取/已读状态投影。
type GlobalMailClaimRead struct {
	PlayerID     int64     `gorm:"column:player_id"`
	GlobalMailID int64     `gorm:"column:global_mail_id"`
	Read         bool      `gorm:"column:is_read"`
	Status       string    `gorm:"column:status"`
	ClaimedAt    int64     `gorm:"column:claimed_at"`
	CreatedAt    time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (GlobalMailClaimRead) TableName() string { return "global_mail_claim" }

// GlobalMailRead 是 global.global_mail 的邮件内容投影。
type GlobalMailRead struct {
	ID         int64     `gorm:"column:id"`
	Title      string    `gorm:"column:title"`
	RewardJSON string    `gorm:"column:reward_json"`
	ExpireAt   int64     `gorm:"column:expire_at"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (GlobalMailRead) TableName() string { return "global_mail" }

// ShopOrderRead 是玩家商店订单投影。
type ShopOrderRead struct {
	ID         string    `gorm:"column:id"`
	PlayerID   int64     `gorm:"column:player_id"`
	BizID      string    `gorm:"column:biz_id"`
	ProductID  string    `gorm:"column:product_id"`
	Currency   string    `gorm:"column:currency"`
	Price      int64     `gorm:"column:price"`
	RewardJSON string    `gorm:"column:reward_json"`
	Status     string    `gorm:"column:status"`
	Reason     string    `gorm:"column:reason"`
	RetryCount int32     `gorm:"column:retry_count"`
	CreatedAt  time.Time `gorm:"column:created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (ShopOrderRead) TableName() string { return "shop_order" }

// PaymentOrderRead 是玩家充值订单投影。
type PaymentOrderRead struct {
	ID        string    `gorm:"column:id"`
	PlayerID  int64     `gorm:"column:player_id"`
	ProductID string    `gorm:"column:product_id"`
	Amount    int64     `gorm:"column:amount"`
	Gold      int64     `gorm:"column:gold"`
	ItemID    int32     `gorm:"column:item_id"`
	ItemCount int64     `gorm:"column:item_count"`
	Status    string    `gorm:"column:status"`
	Channel   string    `gorm:"column:channel"`
	PaidAt    int64     `gorm:"column:paid_at"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PaymentOrderRead) TableName() string { return "payment_order" }

// RiskEventRead 是风控事件投影。
type RiskEventRead struct {
	ID        int64     `gorm:"column:id"`
	PlayerID  int64     `gorm:"column:player_id"`
	EventType string    `gorm:"column:event_type"`
	BattleID  string    `gorm:"column:battle_id"`
	Severity  string    `gorm:"column:severity"`
	Detail    string    `gorm:"column:detail"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (RiskEventRead) TableName() string { return "risk_event" }
