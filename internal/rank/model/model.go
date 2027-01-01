// Package model 定义 rank 服务的持久化模型与赛季配置规则。
package model

import (
	"strings"
	"time"
)

// 赛季与结算状态常量。
const (
	// SeasonStatusActive 表示赛季配置有效；是否处于时间窗口内由起止时间判断。
	SeasonStatusActive = "active"
	// SeasonStatusSettled 表示赛季已完成发奖与榜单快照落库。
	SeasonStatusSettled = "settled"
	// SeasonStatusDisabled 表示运营下架的赛季，不参与当前赛季选择与自动结算。
	SeasonStatusDisabled = "disabled"

	// RewardStatusPending 表示奖励尚未完成发放，可由后台任务重试。
	RewardStatusPending = "pending"
	// RewardStatusCompleted 表示奖励已通过幂等业务键完成发放。
	RewardStatusCompleted = "completed"

	// BoardTotalStars 是赛季总星级榜。
	BoardTotalStars = "total_stars"
	// BoardStage 是赛季关卡榜。
	BoardStage = "stage"
	// BoardMode 是赛季模式榜（挑战/无尽）。
	BoardMode = "mode"
)

// Season 是赛季配置表（global keyspace）。
//
// 赛季配置由 rank 服务启动及后台定时加载到本地只读缓存；
// 单独建表而不是塞进 config 服务，是为了让赛季创建/结算状态和排行榜强绑定，
// 同时仍满足“由 config 或独立表加载”的路线图约定。
type Season struct {
	SeasonID int64  `gorm:"primaryKey;autoIncrement:false" json:"season_id"`
	Name     string `gorm:"column:name;size:128" json:"name"`
	// StartAt/EndAt 为 Unix 秒；StartAt=0 表示立即生效，EndAt=0 表示长期有效不自动结算。
	StartAt int64 `gorm:"column:start_at;index" json:"start_at"`
	EndAt   int64 `gorm:"column:end_at;index" json:"end_at"`
	// StageMin/StageMax 限制计入赛季的关卡范围；两者均为 0 表示不限关卡。
	StageMin int32 `gorm:"column:stage_min" json:"stage_min"`
	StageMax int32 `gorm:"column:stage_max" json:"stage_max"`
	// Modes 用逗号分隔允许的模式（normal/endless/challenge）；空字符串表示全部模式。
	Modes string `gorm:"column:modes;size:128" json:"modes"`
	// RewardRulesJSON 是按名次区间发奖的规则数组，见 reward.RankRule。
	RewardRulesJSON string    `gorm:"column:reward_rules_json;type:text" json:"reward_rules_json"`
	TopN            int32     `gorm:"column:top_n" json:"top_n"`
	Status          string    `gorm:"column:status;size:16;index" json:"status"`
	SettledAt       int64     `gorm:"column:settled_at" json:"settled_at"`
	CreatedAt       time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 指定表名。
func (Season) TableName() string { return "rank_season" }

// ModeList 返回去重后的允许模式列表；空切片表示不限制模式。
func (s *Season) ModeList() []string {
	if s == nil || strings.TrimSpace(s.Modes) == "" {
		return nil
	}
	parts := strings.Split(s.Modes, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.ToLower(strings.TrimSpace(p)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// AllowsMode 判断模式是否在赛季允许范围内。
func (s *Season) AllowsMode(mode string) bool {
	if s == nil {
		return false
	}
	modes := s.ModeList()
	if len(modes) == 0 {
		return true
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	for _, m := range modes {
		if m == mode {
			return true
		}
	}
	return false
}

// AllowsStage 判断关卡是否在赛季允许范围内。
func (s *Season) AllowsStage(stageID int32) bool {
	if s == nil || stageID <= 0 {
		return false
	}
	if s.StageMin <= 0 && s.StageMax <= 0 {
		return true
	}
	if s.StageMin > 0 && stageID < s.StageMin {
		return false
	}
	if s.StageMax > 0 && stageID > s.StageMax {
		return false
	}
	return true
}

// IsActiveAt 判断赛季在指定 Unix 秒是否处于可写入的有效窗口。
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

// SeasonReward 是赛季结算发奖幂等记录（global keyspace）。
//
// 唯一索引 (season_id, player_id) 与 biz_id 双重保障：结算任务重复执行或
// 多实例争抢时不会重复插入，下游 wallet/inventory/player 再以 biz_id 幂等兜底。
type SeasonReward struct {
	ID       int64 `gorm:"primaryKey;autoIncrement:true"`
	SeasonID int64 `gorm:"column:season_id;uniqueIndex:idx_rank_season_reward_player,priority:1"`
	PlayerID int64 `gorm:"column:player_id;uniqueIndex:idx_rank_season_reward_player,priority:2"`
	// 列名用 board_rank 而不是 rank，避免 MySQL 8 窗口函数保留字在原生 SQL 中冲突。
	Rank       int32     `gorm:"column:board_rank"`
	BizID      string    `gorm:"column:biz_id;size:128;uniqueIndex:idx_rank_season_reward_biz"`
	RewardJSON string    `gorm:"column:reward_json;type:text"`
	Status     string    `gorm:"column:status;size:16;index"`
	RetryCount int32     `gorm:"column:retry_count"`
	LastError  string    `gorm:"column:last_error;size:255"`
	CreatedAt  time.Time `gorm:"column:created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (SeasonReward) TableName() string { return "rank_season_reward" }

// SeasonSnapshot 是赛季结算后保存的榜单快照，用于历史榜分页查询。
//
// 唯一索引 (season_id, board, board_key, rank) 使重试写快照幂等；
// board_key 对关卡榜为 stage_id，对模式榜为 mode，总榜为空字符串。
type SeasonSnapshot struct {
	ID       int64  `gorm:"primaryKey;autoIncrement:true"`
	SeasonID int64  `gorm:"column:season_id;uniqueIndex:idx_rank_season_snapshot,priority:1"`
	Board    string `gorm:"column:board;size:16;uniqueIndex:idx_rank_season_snapshot,priority:2"`
	BoardKey string `gorm:"column:board_key;size:64;uniqueIndex:idx_rank_season_snapshot,priority:3"`
	// 同上：避开 MySQL 8 的 RANK 保留字。
	Rank      int32     `gorm:"column:board_rank;uniqueIndex:idx_rank_season_snapshot,priority:4"`
	PlayerID  int64     `gorm:"column:player_id"`
	Score     int32     `gorm:"column:score"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (SeasonSnapshot) TableName() string { return "rank_season_snapshot" }
