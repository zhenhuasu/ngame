// Package model 定义 arena 服务的持久化模型。
//
// 竞技场业务表统一落在 global keyspace（mysql.global_dsn，空时回退主库），
// 避免挑战/战报/排行榜跨玩家查询产生分布式事务；资金发放仍走 wallet/player/inventory
// 的幂等接口，不在 arena 本地维护余额。
package model

import "time"

// 赛季与挑战状态常量。
const (
	SeasonStatusActive   = "active"
	SeasonStatusSettled  = "settled"
	SeasonStatusDisabled = "disabled"

	ChallengeStatusPending = "pending"
	ChallengeStatusSettled = "settled"
	ChallengeStatusExpired = "expired"
	ChallengeStatusFailed  = "failed"

	RewardStatusPending   = "pending"
	RewardStatusCompleted = "completed"
	RewardStatusFailed    = "failed"
)

// Season 是竞技场赛季配置（global keyspace）。
//
// 积分参数、每日次数与奖励规则全部在赛季创建时确定并随挑战快照使用，
// 避免赛季中途调整积分/奖励影响已发生的挑战。
type Season struct {
	SeasonID         int64     `gorm:"column:season_id;primaryKey;autoIncrement:false" json:"season_id"`
	Name             string    `gorm:"column:name;size:128" json:"name"`
	StartAt          int64     `gorm:"column:start_at;index" json:"start_at"`
	EndAt            int64     `gorm:"column:end_at;index" json:"end_at"`
	Status           string    `gorm:"column:status;size:16;index" json:"status"`
	StageID          int32     `gorm:"column:stage_id" json:"stage_id"`
	DailyChallenges  int32     `gorm:"column:daily_challenges" json:"daily_challenges"`
	WinPoints        int32     `gorm:"column:win_points" json:"win_points"`
	LosePoints       int32     `gorm:"column:lose_points" json:"lose_points"`
	DefenseWinPoints int32     `gorm:"column:defense_win_points" json:"defense_win_points"`
	DefenseDailyCap  int32     `gorm:"column:defense_daily_cap" json:"defense_daily_cap"`
	RewardRulesJSON  string    `gorm:"column:reward_rules_json;type:text" json:"reward_rules_json"`
	TopN             int32     `gorm:"column:top_n" json:"top_n"`
	SettledAt        int64     `gorm:"column:settled_at" json:"settled_at"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 指定表名。
func (Season) TableName() string { return "arena_season" }

// IsActiveAt 判断赛季在指定 Unix 秒是否处于可挑战窗口。
func (s *Season) IsActiveAt(now int64) bool {
	if s == nil || s.Status != SeasonStatusActive {
		return false
	}
	if s.StartAt > 0 && now < s.StartAt {
		return false
	}
	if s.EndAt > 0 && now >= s.EndAt {
		return false
	}
	return true
}

// Defense 是玩家防守阵容的版本化快照（global keyspace）。
//
// (player_id, season_id, version) 唯一，旧版本保留供在途挑战与历史战报引用；
// towers_json/skill_ids_json 保存服务端校验后的塔位/塔等级/技能列表，
// 塔等级始终由服务端按 inventory 真实数据覆盖，不信任客户端上报值。
type Defense struct {
	ID           int64     `gorm:"primaryKey;autoIncrement:true"`
	PlayerID     int64     `gorm:"column:player_id;uniqueIndex:idx_arena_defense_ver,priority:1;index"`
	SeasonID     int64     `gorm:"column:season_id;uniqueIndex:idx_arena_defense_ver,priority:2;index"`
	Version      int32     `gorm:"column:version;uniqueIndex:idx_arena_defense_ver,priority:3"`
	StageID      int32     `gorm:"column:stage_id"`
	TowersJSON   string    `gorm:"column:towers_json;type:text"`
	SkillIDsJSON string    `gorm:"column:skill_ids_json;type:text"`
	IsCurrent    bool      `gorm:"column:is_current;index"`
	CreatedAt    time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (Defense) TableName() string { return "arena_defense" }

// TowerSnapshot 是防守快照中的单座塔（与 engine.ArenaTowerConfig 字段对齐）。
type TowerSnapshot struct {
	SlotID  int32 `json:"slot_id"`
	TowerID int32 `json:"tower_id"`
	Level   int32 `json:"level"`
}

// Challenge 记录一场竞技场挑战及其回放摘要（global keyspace）。
//
// (challenge_id) 由雪花 ID 唯一；结算事件以 challenge_id/battle_id 绑定校验，
// 积分日志唯一键 (challenge_id, player_id) 保证重复投递不会重复加减分。
type Challenge struct {
	ChallengeID         int64     `gorm:"column:challenge_id;primaryKey;autoIncrement:false" json:"challenge_id"`
	SeasonID            int64     `gorm:"column:season_id;index:idx_arena_challenge_season,priority:1" json:"season_id"`
	AttackerID          int64     `gorm:"column:attacker_id;index:idx_arena_challenge_attacker,priority:1" json:"attacker_id"`
	DefenderID          int64     `gorm:"column:defender_id;index:idx_arena_challenge_defender,priority:1" json:"defender_id"`
	DefenseVersion      int32     `gorm:"column:defense_version" json:"defense_version"`
	StageID             int32     `gorm:"column:stage_id" json:"stage_id"`
	Seed                uint64    `gorm:"column:seed" json:"seed"`
	BattleID            string    `gorm:"column:battle_id;size:64;index" json:"battle_id"`
	Status              string    `gorm:"column:status;size:16;index" json:"status"`
	AttackerWon         bool      `gorm:"column:attacker_won" json:"attacker_won"`
	DestroyedTowers     int32     `gorm:"column:destroyed_towers" json:"destroyed_towers"`
	DefenseBaseHP       int64     `gorm:"column:defense_base_hp" json:"defense_base_hp"`
	AttackerRatingDelta int32     `gorm:"column:attacker_rating_delta" json:"attacker_rating_delta"`
	DefenderRatingDelta int32     `gorm:"column:defender_rating_delta" json:"defender_rating_delta"`
	Summary             string    `gorm:"column:summary;size:255" json:"summary"`
	CreatedAt           time.Time `gorm:"column:created_at;index" json:"created_at"`
	SettledAt           int64     `gorm:"column:settled_at" json:"settled_at"`
}

// TableName 指定表名。
func (Challenge) TableName() string { return "arena_challenge" }

// DailyCounter 是玩家每日挑战次数计数，唯一键 (season_id, player_id, day) 保证
// DB 层原子扣减；Redis 仅作快速拒绝缓存，最终正确性由本表兜底。
type DailyCounter struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	SeasonID  int64     `gorm:"column:season_id;uniqueIndex:idx_arena_daily,priority:1"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_arena_daily,priority:2"`
	Day       string    `gorm:"column:counter_day;size:8;uniqueIndex:idx_arena_daily,priority:3"`
	Used      int32     `gorm:"column:used"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (DailyCounter) TableName() string { return "arena_daily_counter" }

// PlayerRating 是玩家赛季积分与胜负统计，积分与排名统一以 DB 为权威数据源。
type PlayerRating struct {
	PlayerID      int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	SeasonID      int64     `gorm:"column:season_id;primaryKey;autoIncrement:false;index:idx_arena_rating_season,priority:1"`
	Rating        int32     `gorm:"column:rating;index:idx_arena_rating_season,priority:2,sort:desc"`
	Wins          int32     `gorm:"column:wins"`
	Losses        int32     `gorm:"column:losses"`
	DefenseWins   int32     `gorm:"column:defense_wins"`
	DefenseLosses int32     `gorm:"column:defense_losses"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerRating) TableName() string { return "arena_player_rating" }

// RatingLog 是积分变动幂等流水，(challenge_id, player_id) 唯一防止重复结算加分。
type RatingLog struct {
	ID          int64     `gorm:"primaryKey;autoIncrement:true"`
	ChallengeID int64     `gorm:"column:challenge_id;uniqueIndex:idx_arena_rating_log,priority:1"`
	PlayerID    int64     `gorm:"column:player_id;uniqueIndex:idx_arena_rating_log,priority:2;index"`
	SeasonID    int64     `gorm:"column:season_id;index"`
	Delta       int32     `gorm:"column:delta"`
	Reason      string    `gorm:"column:reason;size:32"`
	CreatedAt   time.Time `gorm:"column:created_at;index"`
}

// TableName 指定表名。
func (RatingLog) TableName() string { return "arena_rating_log" }

// SeasonReward 是赛季结算发奖幂等记录，(season_id, player_id) 与 biz_id 双重唯一。
type SeasonReward struct {
	ID         int64     `gorm:"primaryKey;autoIncrement:true"`
	SeasonID   int64     `gorm:"column:season_id;uniqueIndex:idx_arena_season_reward_player,priority:1"`
	PlayerID   int64     `gorm:"column:player_id;uniqueIndex:idx_arena_season_reward_player,priority:2"`
	Rank       int32     `gorm:"column:board_rank"`
	BizID      string    `gorm:"column:biz_id;size:128;uniqueIndex"`
	RewardJSON string    `gorm:"column:reward_json;type:text"`
	Status     string    `gorm:"column:status;size:16;index"`
	RetryCount int32     `gorm:"column:retry_count"`
	LastError  string    `gorm:"column:last_error;size:255"`
	CreatedAt  time.Time `gorm:"column:created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (SeasonReward) TableName() string { return "arena_season_reward" }

// SeasonSnapshot 是赛季结算积分榜快照，唯一键保证重试写快照幂等。
type SeasonSnapshot struct {
	ID        int64     `gorm:"primaryKey;autoIncrement:true"`
	SeasonID  int64     `gorm:"column:season_id;uniqueIndex:idx_arena_snapshot,priority:1;uniqueIndex:idx_arena_snapshot_player,priority:1"`
	Rank      int32     `gorm:"column:board_rank;uniqueIndex:idx_arena_snapshot,priority:2"`
	PlayerID  int64     `gorm:"column:player_id;uniqueIndex:idx_arena_snapshot_player,priority:2"`
	Rating    int32     `gorm:"column:rating"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (SeasonSnapshot) TableName() string { return "arena_season_snapshot" }
