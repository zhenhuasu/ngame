// Package model 定义 shop 虚拟商店服务的持久化模型。
package model

import "time"

// 订单状态机：created → charged → delivered；created 超时未扣款会 closed，
// 余额不足或补偿超过上限进入 failed 终态。所有状态迁移均使用条件更新，
// 多副本并发推进同一订单时只有一个能成功。
const (
	StatusCreated   = "created"
	StatusCharged   = "charged"
	StatusDelivered = "delivered"
	StatusFailed    = "failed"
	StatusClosed    = "closed"
)

// Order 是虚拟商品购买订单（player_sharded，按 player_id 分片）。
//
// 商品价格与奖励在下单时快照到订单：后续运营调整 shop_product 不影响已创建订单，
// 也让后台补偿可以在商品下架后继续完成发货。
type Order struct {
	ID          string    `gorm:"column:id;primaryKey;size:64"`
	PlayerID    int64     `gorm:"column:player_id;uniqueIndex:idx_shop_order_biz,priority:1;index:idx_shop_order_player_product,priority:1"`
	BizID       string    `gorm:"column:biz_id;size:64;uniqueIndex:idx_shop_order_biz,priority:2"`
	ProductID   string    `gorm:"column:product_id;size:64;index:idx_shop_order_player_product,priority:2"`
	Currency    string    `gorm:"column:currency;size:16"`
	Price       int64     `gorm:"column:price"`
	RewardJSON  string    `gorm:"column:reward_json;type:text"`
	Status      string    `gorm:"column:status;size:16;index:idx_shop_order_status_updated,priority:1"`
	Reason      string    `gorm:"column:reason;size:128"`
	RetryCount  int32     `gorm:"column:retry_count"`
	LimitPeriod string    `gorm:"column:limit_period;size:32"` // 下单时占用的限购周期，失败/关闭时按此归还额度
	CreatedAt   time.Time `gorm:"column:created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;index:idx_shop_order_status_updated,priority:2"`
}

// TableName 指定表名。
func (Order) TableName() string { return "shop_order" }

// PurchaseLimit 记录玩家在某个限购周期内已购买某商品的次数（player_sharded）。
//
// 限购以 DB 事务与唯一键为准，Redis 仅做快速拒绝；period_key 对 daily 为日期、
// weekly 为 ISO 周、permanent 为固定字符串，none 类型不写此表。
type PurchaseLimit struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	ProductID string    `gorm:"column:product_id;primaryKey;size:64"`
	PeriodKey string    `gorm:"column:period_key;primaryKey;size:32"`
	Used      int32     `gorm:"column:used"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PurchaseLimit) TableName() string { return "shop_purchase_limit" }
