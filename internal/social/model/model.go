// Package model 定义 social 服务的持久化模型。
//
// 社交业务表统一落在 global keyspace（通过 mysql.global_dsn 访问），
// 避免跨玩家分片查询好友/公会/聊天/Boss 时产生分布式事务；
// 体力余额与流水仍在 wallet 的 player_sharded 账本中，保证资金级强一致。
package model

import "time"

// FriendRelation 是有向好友关系行，互为好友会写入两条记录。
//
// 采用双向双行而不是规范化为单行 pair，是为了按 player_id 直接主键前缀分页，
// 列表查询不需要 OR 条件或二次排序；好友数量受配置上限约束，写入成本可控。
type FriendRelation struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	FriendID  int64     `gorm:"column:friend_id;primaryKey;autoIncrement:false"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (FriendRelation) TableName() string { return "friend_relation" }

// FriendRequest 是好友申请。同一对方向只保留一条记录，被拒绝后可重新发起。
type FriendRequest struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	FromPlayerID int64     `gorm:"column:from_player_id;uniqueIndex:idx_friend_req_pair,priority:1"`
	ToPlayerID   int64     `gorm:"column:to_player_id;uniqueIndex:idx_friend_req_pair,priority:2"`
	Message      string    `gorm:"column:message;size:255"`
	Status       string    `gorm:"column:status;size:16;index"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (FriendRequest) TableName() string { return "friend_request" }

// FriendBlacklist 是单向黑名单：拉黑后禁止对方加好友、赠礼与助战。
type FriendBlacklist struct {
	PlayerID        int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	BlockedPlayerID int64     `gorm:"column:blocked_player_id;primaryKey;autoIncrement:false"`
	Reason          string    `gorm:"column:reason;size:255"`
	CreatedAt       time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (FriendBlacklist) TableName() string { return "friend_blacklist" }

// FriendGift 记录每日好友体力互赠。
//
// (from_player_id, to_player_id, gift_date) 唯一键是最终配额保障：
// Redis 计数失效或重复请求时仍不会重复赠送；biz_id 作为 wallet 入账幂等键，
// 即使发放钱包失败后重试 Claim，也不会重复入账。
type FriendGift struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	FromPlayerID int64     `gorm:"column:from_player_id;uniqueIndex:idx_friend_gift_daily,priority:1"`
	ToPlayerID   int64     `gorm:"column:to_player_id;uniqueIndex:idx_friend_gift_daily,priority:2"`
	GiftDate     string    `gorm:"column:gift_date;size:8;uniqueIndex:idx_friend_gift_daily,priority:3"`
	Amount       int64     `gorm:"column:amount"`
	Status       string    `gorm:"column:status;size:16;index"`
	BizID        string    `gorm:"column:biz_id;size:128;uniqueIndex"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (FriendGift) TableName() string { return "friend_gift" }

// Guild 是公会实体，实体与成员分表存储。
type Guild struct {
	ID          int64     `gorm:"primaryKey;autoIncrement:false"`
	Name        string    `gorm:"column:name;size:64;uniqueIndex"`
	Notice      string    `gorm:"column:notice;size:512"`
	LeaderID    int64     `gorm:"column:leader_id;index"`
	Level       int32     `gorm:"column:level"`
	Exp         int64     `gorm:"column:exp"`
	MemberCount int32     `gorm:"column:member_count"`
	MaxMembers  int32     `gorm:"column:max_members"`
	JoinType    string    `gorm:"column:join_type;size:16"`
	Status      string    `gorm:"column:status;size:16;index"`
	CreatedAt   time.Time `gorm:"column:created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (Guild) TableName() string { return "guild" }

// GuildMember 以 player_id 为主键，保证一个玩家只能加入一个公会。
type GuildMember struct {
	PlayerID     int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	GuildID      int64     `gorm:"column:guild_id;index"`
	Role         string    `gorm:"column:role;size:16"`
	Contribution int64     `gorm:"column:contribution"`
	JoinedAt     time.Time `gorm:"column:joined_at"`
}

// TableName 指定表名。
func (GuildMember) TableName() string { return "guild_member" }

// GuildApplication 是入会申请，同一玩家对同一公会保留一条记录以复用历史状态。
type GuildApplication struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	GuildID   int64     `gorm:"column:guild_id;uniqueIndex:idx_guild_app_pair,priority:1"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_guild_app_pair,priority:2"`
	Message   string    `gorm:"column:message;size:255"`
	Status    string    `gorm:"column:status;size:16;index"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (GuildApplication) TableName() string { return "guild_application" }

// GuildDonation 记录每日金币捐献；唯一键保证同一玩家每日只扣一次金币。
type GuildDonation struct {
	ID           int64  `gorm:"primaryKey;autoIncrement:true"`
	PlayerID     int64  `gorm:"column:player_id;uniqueIndex:idx_guild_donation_daily,priority:1"`
	DonateDate   string `gorm:"column:donate_date;size:8;uniqueIndex:idx_guild_donation_daily,priority:2"`
	GuildID      int64  `gorm:"column:guild_id;index"`
	Gold         int64  `gorm:"column:gold"`
	ExpGain      int64  `gorm:"column:exp_gain"`
	Contribution int64  `gorm:"column:contribution"`
	BizID        string `gorm:"column:biz_id;size:128;uniqueIndex"`
	// Status: pending（已占位待扣款）/ paid（已扣款并计入公会）。
	Status    string    `gorm:"column:status;size:16;index"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (GuildDonation) TableName() string { return "guild_donation" }

// ChatMessage 是聊天消息；最近消息缓存到 Redis，超出缓存或历史查询回查本表。
type ChatMessage struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:false"`
	Channel      string    `gorm:"column:channel;size:16;index:idx_chat_channel_id,priority:1;index:idx_chat_created,priority:1"`
	GuildID      int64     `gorm:"column:guild_id;index:idx_chat_guild_id,priority:1"`
	SenderID     int64     `gorm:"column:sender_id;index"`
	SenderName   string    `gorm:"column:sender_name;size:64"`
	Content      string    `gorm:"column:content;size:512"`
	Status       string    `gorm:"column:status;size:16;index"`
	DeletedBy    int64     `gorm:"column:deleted_by"`
	DeleteReason string    `gorm:"column:delete_reason;size:255"`
	CreatedAt    time.Time `gorm:"column:created_at;index:idx_chat_channel_id,priority:2;index:idx_chat_created,priority:2"`
}

// TableName 指定表名。
func (ChatMessage) TableName() string { return "chat_message" }

// ChatReport 是玩家举报记录；同一玩家对同一消息只允许举报一次。
type ChatReport struct {
	ID         int64     `gorm:"primaryKey;autoIncrement:true"`
	MessageID  int64     `gorm:"column:message_id;uniqueIndex:idx_chat_report_msg_user,priority:1"`
	ReporterID int64     `gorm:"column:reporter_id;uniqueIndex:idx_chat_report_msg_user,priority:2"`
	Reason     string    `gorm:"column:reason;size:255"`
	Status     string    `gorm:"column:status;size:16;index"`
	Handler    string    `gorm:"column:handler;size:64"`
	Remark     string    `gorm:"column:remark;size:255"`
	CreatedAt  time.Time `gorm:"column:created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (ChatReport) TableName() string { return "chat_report" }

// BossInstance 是公会/世界 Boss 实例，HP 以 Redis 为主、本表保存快照支持故障修复。
type BossInstance struct {
	BossID                  string    `gorm:"column:boss_id;primaryKey;size:64"`
	Scope                   string    `gorm:"column:scope;size:16;index"`
	GuildID                 int64     `gorm:"column:guild_id;index"`
	Name                    string    `gorm:"column:name;size:128"`
	Level                   int32     `gorm:"column:level"`
	MaxHP                   int64     `gorm:"column:max_hp"`
	HP                      int64     `gorm:"column:hp"`
	StageID                 int32     `gorm:"column:stage_id"`
	DamageBase              int64     `gorm:"column:damage_base"`
	DamagePerStar           int64     `gorm:"column:damage_per_star"`
	DamagePerKill           int64     `gorm:"column:damage_per_kill"`
	WinBonus                int64     `gorm:"column:win_bonus"`
	MaxChallengesPerDay     int32     `gorm:"column:max_challenges_per_day"`
	StartAt                 int64     `gorm:"column:start_at"`
	EndAt                   int64     `gorm:"column:end_at"`
	Status                  string    `gorm:"column:status;size:16;index"`
	ParticipationRewardJSON string    `gorm:"column:participation_reward_json;type:text"`
	RankRewardsJSON         string    `gorm:"column:rank_rewards_json;type:text"`
	LastHitRewardJSON       string    `gorm:"column:last_hit_reward_json;type:text"`
	CreatedByID             int64     `gorm:"column:created_by_id"`
	CreatedBy               string    `gorm:"column:created_by;size:64"`
	CreateReason            string    `gorm:"column:create_reason;size:255"`
	RequestID               string    `gorm:"column:request_id;size:64"`
	SettledAt               int64     `gorm:"column:settled_at"`
	CreatedAt               time.Time `gorm:"column:created_at"`
	UpdatedAt               time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (BossInstance) TableName() string { return "boss_instance" }

// BossDamage 是经验证战斗结算换算出的 Boss 伤害，battle_id 唯一保证事件重投不重复累计。
type BossDamage struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	BossID    string    `gorm:"column:boss_id;size:64;index:idx_boss_damage_boss,priority:1"`
	PlayerID  int64     `gorm:"column:player_id;index:idx_boss_damage_player,priority:1"`
	BattleID  string    `gorm:"column:battle_id;size:64;uniqueIndex"`
	Damage    int64     `gorm:"column:damage"`
	Stars     int32     `gorm:"column:stars"`
	Killed    int32     `gorm:"column:killed"`
	CreatedAt time.Time `gorm:"column:created_at;index:idx_boss_damage_boss,priority:2;index:idx_boss_damage_player,priority:2"`
}

// TableName 指定表名。
func (BossDamage) TableName() string { return "boss_damage" }

// BossChallenge 记录 Boss 挑战开局，用于每日次数限制与战斗归属追踪。
type BossChallenge struct {
	ID            int64     `gorm:"primaryKey;autoIncrement:false"`
	BossID        string    `gorm:"column:boss_id;size:64;index:idx_boss_challenge_daily,priority:1"`
	PlayerID      int64     `gorm:"column:player_id;index:idx_boss_challenge_daily,priority:2"`
	ChallengeDate string    `gorm:"column:challenge_date;size:8;index:idx_boss_challenge_daily,priority:3"`
	BattleID      string    `gorm:"column:battle_id;size:64;uniqueIndex"`
	CreatedAt     time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (BossChallenge) TableName() string { return "boss_challenge" }

// BossReward 记录 Boss 结算奖励发放，唯一 biz_id 保证结算重跑不重复发奖。
type BossReward struct {
	ID         int64     `gorm:"primaryKey;autoIncrement:true"`
	BossID     string    `gorm:"column:boss_id;size:64;uniqueIndex:idx_boss_reward_unique,priority:1"`
	PlayerID   int64     `gorm:"column:player_id;uniqueIndex:idx_boss_reward_unique,priority:2"`
	RewardType string    `gorm:"column:reward_type;size:16;uniqueIndex:idx_boss_reward_unique,priority:3"`
	BizID      string    `gorm:"column:biz_id;size:128;uniqueIndex"`
	RewardJSON string    `gorm:"column:reward_json;type:text"`
	Status     string    `gorm:"column:status;size:16"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (BossReward) TableName() string { return "boss_reward" }

// AssistUsage 记录玩家每日助战次数，防止并发突破每日上限。
type AssistUsage struct {
	PlayerID   int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	AssistDate string    `gorm:"column:assist_date;size:8;primaryKey;autoIncrement:false"`
	Used       int32     `gorm:"column:used"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (AssistUsage) TableName() string { return "assist_usage" }
