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
	// SubjectShopPurchased 是虚拟商品订单发货成功后的事件，任务/成就消费它累计购买与消费进度。
	SubjectShopPurchased = "shop.purchased"
	// SubjectPlayerLogin 是账号登录成功事件，用于每日登录任务与登录类活动。
	SubjectPlayerLogin = "player.login"
	// SubjectArenaChallengeSettled 是竞技场挑战校验完成后发布的专用事件，
	// arena 消费它更新积分/战报/排行；与普通 battle.settled 隔离，避免污染关卡奖励与榜单。
	SubjectArenaChallengeSettled = "arena.challenge_settled"
)

// PaymentSucceeded 是支付成功事件。mail 订阅它给玩家发放到账邮件。
type PaymentSucceeded struct {
	// EventID 是消费端幂等键；旧版本缺省时消费端按 order_id 派生。
	EventID   string `json:"event_id,omitempty"`
	OrderID   string `json:"order_id"`
	PlayerID  int64  `json:"player_id"`
	ProductID string `json:"product_id"`
	Amount    int64  `json:"amount"`
	Gold      int64  `json:"gold"`
	ItemID    int32  `json:"item_id"`
	ItemCount int64  `json:"item_count"`
	PaidAt    int64  `json:"paid_at"`
}

// ShopPurchased 是虚拟商品订单进入 delivered 后发布的事件。
// 仅在发货完成后发布，任务/成就消费时以 event_id 幂等，重复投递不会重复计数。
type ShopPurchased struct {
	EventID     string `json:"event_id,omitempty"`
	OrderID     string `json:"order_id"`
	PlayerID    int64  `json:"player_id"`
	ProductID   string `json:"product_id"`
	Currency    string `json:"currency"`
	Price       int64  `json:"price"`
	PurchasedAt int64  `json:"purchased_at"`
}

// PlayerLogin 是账号登录成功事件，供登录类任务按天计次。
type PlayerLogin struct {
	EventID  string `json:"event_id,omitempty"`
	PlayerID int64  `json:"player_id"`
	LoginAt  int64  `json:"login_at"`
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
	// EventID 是任务/成就进度消费的幂等键；旧版本缺省时按 battle_id 派生。
	EventID  string `json:"event_id,omitempty"`
	BattleID string `json:"battle_id"`
	PlayerID int64  `json:"player_id"`
	StageID  int32  `json:"stage_id"`
	Stars    int32  `json:"stars"`
	Ticks    int32  `json:"ticks"`
	Gold     int64  `json:"gold"`
	Exp      int64  `json:"exp"`
	// Verified 表示服务端已通过重放或规则校验；只有 true 才累计任务进度。
	Verified bool  `json:"verified"`
	Won      bool  `json:"won"`
	Killed   int32 `json:"killed"`
	// Mode 为关卡模式（normal/endless/challenge），便于后续模式类任务扩展。
	Mode string `json:"mode,omitempty"`
	// BossID/ChallengeID 仅在 Boss 挑战战斗结算时携带，供 social 换算伤害并幂等累计。
	BossID      string `json:"boss_id,omitempty"`
	ChallengeID string `json:"challenge_id,omitempty"`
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

// ArenaChallengeSettled 是竞技场挑战结算事件（仅 arena 服务消费）。
//
// Verified=false 表示服务端重放/规则校验拒绝，arena 据此把挑战标记为 failed，
// 不计积分也不发放奖励；Verified=true 时才按 Won 更新双方积分并写入战报。
type ArenaChallengeSettled struct {
	EventID         string `json:"event_id,omitempty"`
	ChallengeID     int64  `json:"challenge_id"`
	BattleID        string `json:"battle_id"`
	AttackerID      int64  `json:"attacker_id"`
	DefenderID      int64  `json:"defender_id"`
	Verified        bool   `json:"verified"`
	Reason          string `json:"reason,omitempty"`
	Won             bool   `json:"won"`
	Stars           int32  `json:"stars"`
	DestroyedTowers int32  `json:"destroyed_towers"`
	DefenseBaseHP   int64  `json:"defense_base_hp"`
	Ticks           int32  `json:"ticks"`
	Gold            int64  `json:"gold"`
}
