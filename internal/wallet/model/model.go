// Package model 定义 wallet 金币账本服务的持久化模型。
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
