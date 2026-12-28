// Package model 定义 payment 服务的持久化模型。
package model

import "time"

// 订单状态机：created → closing → closed；created → paid → delivered；paid/delivered → refunding → refunded。
// closing 为渠道关单占位态，期间拒绝支付回调推进；refunding/refunded 禁止重复支付/关单。
const (
	StatusCreated   = "created"
	StatusClosing   = "closing"
	StatusPaid      = "paid"
	StatusDelivered = "delivered"
	StatusClosed    = "closed"
	StatusRefunding = "refunding"
	StatusRefunded  = "refunded"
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

// Refund 是充值订单整单退款单（global keyspace）。
//
// 退款先扣回钱包金币再请求渠道退款；wallet_refunded 与 channel_refunded 分别记录两步结果，
// 任一步失败都可通过同一 refund_id / biz_id 幂等重试补齐，不会出现“渠道已退但金币未扣回”。
type Refund struct {
	ID                  int64     `gorm:"primaryKey;autoIncrement:true"`
	RefundID            string    `gorm:"column:refund_id;size:64;uniqueIndex"`
	OrderID             string    `gorm:"column:order_id;size:64;uniqueIndex"`
	PlayerID            int64     `gorm:"column:player_id;index"`
	BizID               string    `gorm:"column:biz_id;size:64;uniqueIndex"`
	Amount              int64     `gorm:"column:amount"`
	Gold                int64     `gorm:"column:gold"`
	Status              string    `gorm:"column:status;size:16"`
	PreviousOrderStatus string    `gorm:"column:previous_order_status;size:16"`
	Reason              string    `gorm:"column:reason;size:255"`
	Operator            string    `gorm:"column:operator;size:64"`
	ApprovalID          string    `gorm:"column:approval_id;size:64"`
	WalletRefunded      bool      `gorm:"column:wallet_refunded"`
	ChannelRefunded     bool      `gorm:"column:channel_refunded"`
	ChannelRefundID     string    `gorm:"column:channel_refund_id;size:128"`
	ItemRecoveryJSON    string    `gorm:"column:item_recovery_json;type:text"`
	ErrorMessage        string    `gorm:"column:error_message;size:255"`
	CreatedAt           time.Time `gorm:"column:created_at"`
	UpdatedAt           time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (Refund) TableName() string { return "payment_refund" }

// 退款单状态。
const (
	RefundStatusPending   = "pending"
	RefundStatusCompleted = "completed"
	RefundStatusFailed    = "failed"
)
