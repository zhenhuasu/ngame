// Package model 定义 payment 服务的持久化模型。
package model

import "time"

// 订单状态机：created → paid → delivered；closed 为关单终态。
const (
	StatusCreated   = "created"
	StatusPaid      = "paid"
	StatusDelivered = "delivered"
	StatusClosed    = "closed"
)

// Order 是充值订单。
type Order struct {
	ID        string    `gorm:"column:id;primaryKey;size:64"`
	PlayerID  int64     `gorm:"column:player_id;index"`
	ProductID string    `gorm:"column:product_id;size:64"`
	Amount    int64     `gorm:"column:amount"` // 金额（分）
	Gold      int64     `gorm:"column:gold"`   // 到账金币
	ItemID    int32     `gorm:"column:item_id"`
	ItemCount int64     `gorm:"column:item_count"`
	Status    string    `gorm:"column:status;size:16;index"`
	Channel   string    `gorm:"column:channel;size:16"`
	PaidAt    int64     `gorm:"column:paid_at"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (Order) TableName() string { return "payment_order" }

// Callback 记录渠道回调原文与签名，(order_id, signature) 唯一用于回调幂等。
type Callback struct {
	ID        int64  `gorm:"primaryKey;autoIncrement:true"`
	OrderID   string `gorm:"column:order_id;size:64;uniqueIndex:idx_cb_order_sig"`
	Channel   string `gorm:"column:channel;size:16"`
	Signature string `gorm:"column:signature;size:128;uniqueIndex:idx_cb_order_sig"`
	Payload   string `gorm:"column:payload;type:text"`
	// 单列索引支撑 retention 分批清理过期回调原文
	CreatedAt time.Time `gorm:"column:created_at;index"`
}

// TableName 指定表名。
func (Callback) TableName() string { return "payment_callback" }
