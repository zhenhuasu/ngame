// Package model 定义 wallet 多币种强一致账本服务的持久化模型。
package model

import "time"

// GoldAccount 是玩家金币余额账户。
//
// 余额只是账本流水的物化结果，任何变更都必须与 gold_ledger 在同一事务提交，
// 因此这里不保存业务来源，避免余额与流水出现不一致时无法追溯。
type GoldAccount struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	Balance   int64     `gorm:"column:balance"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (GoldAccount) TableName() string { return "gold_account" }

// GoldLedger 是金币变动流水，承担幂等与审计职责。
//
// (player_id, biz_type, biz_id) 唯一：上游重试、消息重投或支付回调重复时，
// 只要业务流水号一致就只会入账一次，从存储层保证「不丢不重」。
type GoldLedger struct {
	ID           int64  `gorm:"primaryKey;autoIncrement:true"`
	PlayerID     int64  `gorm:"column:player_id;uniqueIndex:idx_gold_biz"`
	BizType      string `gorm:"column:biz_type;size:32;uniqueIndex:idx_gold_biz"`
	BizID        string `gorm:"column:biz_id;size:128;uniqueIndex:idx_gold_biz"`
	Amount       int64  `gorm:"column:amount"`
	BalanceAfter int64  `gorm:"column:balance_after"`
	// 单列索引支撑 retention 分批清理（默认关闭，账本是幂等去重依据）
	CreatedAt time.Time `gorm:"column:created_at;index"`
}

// TableName 指定表名。
func (GoldLedger) TableName() string { return "gold_ledger" }

// DiamondAccount 是玩家钻石余额账户。
//
// 与金币账户分开建表而不是共享一张表按 currency 区分：金币与钻石业务额度、
// 对账口径和 retention 策略不同，独立表可让各自唯一键与索引更紧凑，
// 也避免高并发的金币写入与钻石写入争用同一批数据页。
type DiamondAccount struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	Balance   int64     `gorm:"column:balance"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (DiamondAccount) TableName() string { return "diamond_account" }

// DiamondLedger 是钻石变动流水，唯一键语义与金币流水一致。
type DiamondLedger struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	PlayerID     int64     `gorm:"column:player_id;uniqueIndex:idx_diamond_biz"`
	BizType      string    `gorm:"column:biz_type;size:32;uniqueIndex:idx_diamond_biz"`
	BizID        string    `gorm:"column:biz_id;size:128;uniqueIndex:idx_diamond_biz"`
	Amount       int64     `gorm:"column:amount"`
	BalanceAfter int64     `gorm:"column:balance_after"`
	CreatedAt    time.Time `gorm:"column:created_at;index"`
}

// TableName 指定表名。
func (DiamondLedger) TableName() string { return "diamond_ledger" }

// StaminaAccount 是玩家体力余额账户。
//
// 体力当前仅通过好友互赠获得与消耗，后续自然恢复/战斗消耗接入时仍需复用同一
// 强一致账本，避免把体力做成玩家表上的可漂移字段。
type StaminaAccount struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	Balance   int64     `gorm:"column:balance"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StaminaAccount) TableName() string { return "stamina_account" }

// StaminaLedger 是体力变动流水，唯一键语义与金币/钻石流水一致。
type StaminaLedger struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	PlayerID     int64     `gorm:"column:player_id;uniqueIndex:idx_stamina_biz"`
	BizType      string    `gorm:"column:biz_type;size:32;uniqueIndex:idx_stamina_biz"`
	BizID        string    `gorm:"column:biz_id;size:128;uniqueIndex:idx_stamina_biz"`
	Amount       int64     `gorm:"column:amount"`
	BalanceAfter int64     `gorm:"column:balance_after"`
	CreatedAt    time.Time `gorm:"column:created_at;index"`
}

// TableName 指定表名。
func (StaminaLedger) TableName() string { return "stamina_ledger" }
