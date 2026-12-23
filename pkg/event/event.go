// Package event 定义服务间通过消息中间件传递的事件契约。
//
// 生产方与消费方共用这些结构，避免字段名漂移；底层驱动可以是 NATS 或 Kafka。
package event

// 消息主题。
const (
	SubjectBattleSettled           = "battle.settled"
	SubjectBattleRecorded          = "battle.recorded"
	SubjectPlayerReward            = "player.rewarded"
	SubjectPaymentSuccess          = "payment.succeeded"
	SubjectInventoryGrantRequested = "inventory.grant_requested"
	SubjectRiskEvent               = "risk.event"
)

// PaymentSucceeded 是支付成功事件。mail 订阅它给玩家发放到账邮件。
type PaymentSucceeded struct {
	OrderID   string `json:"order_id"`
	PlayerID  int64  `json:"player_id"`
	ProductID string `json:"product_id"`
	Amount    int64  `json:"amount"`
	Gold      int64  `json:"gold"`
	ItemID    int32  `json:"item_id"`
	ItemCount int64  `json:"item_count"`
	PaidAt    int64  `json:"paid_at"`
}

// RiskEvent 是风险事件告警消息，用于对接外部风控/告警系统。
type RiskEvent struct {
	ID        int64  `json:"id"`
	EventType string `json:"event_type"`
	PlayerID  int64  `json:"player_id"`
	BattleID  string `json:"battle_id"`
	Severity  string `json:"severity"`
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"created_at"`
}

// BattleSettled 是战斗校验通过后发布的事件。
// player 订阅它来发放奖励、更新进度；rank 订阅它来更新排行榜。
type BattleSettled struct {
	BattleID string `json:"battle_id"`
	PlayerID int64  `json:"player_id"`
	StageID  int32  `json:"stage_id"`
	Stars    int32  `json:"stars"`
	Ticks    int32  `json:"ticks"`
	Gold     int64  `json:"gold"`
	Exp      int64  `json:"exp"`
}

// BattleRecorded 是战斗记录留痕事件，由 analytics 服务消费写入 ClickHouse。
// 包含校验通过与被拒绝的记录，便于风控离线分析与回放。
type BattleRecorded struct {
	ID          int64  `json:"id"`
	BattleID    string `json:"battle_id"`
	PlayerID    int64  `json:"player_id"`
	StageID     int32  `json:"stage_id"`
	Seed        uint64 `json:"seed"`
	ActionsJSON string `json:"actions_json"`
	ResultJSON  string `json:"result_json"`
	Verified    bool   `json:"verified"`
	VerifyMode  string `json:"verify_mode"`
	CreatedAt   int64  `json:"created_at"`
}

// InventoryGrantRequested 是最终一致道具发放请求。
// inventory 消费后以 biz_id 幂等写入 inventory_ledger，重复投递不会重复发道具。
type InventoryGrantRequested struct {
	PlayerID int64  `json:"player_id"`
	ItemID   int32  `json:"item_id"`
	Count    int64  `json:"count"`
	BizID    string `json:"biz_id"`
}
