// Package model 定义 player 服务留存与成长数据的持久化模型。
package model

import "time"

// PlayerSignin 记录玩家每日签到，主键 (player_id, sign_date) 防止同一天重复签到。
//
// sign_date 使用服务端配置时区的 YYYYMMDD 字符串，便于按自然日唯一约束与索引查询；
// streak 保存签到当天的连续签到天数，避免每天回溯大量历史记录。
type PlayerSignin struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	SignDate  string    `gorm:"column:sign_date;size:8;primaryKey"`
	Streak    int32     `gorm:"column:streak"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (PlayerSignin) TableName() string { return "player_signin" }

// PlayerQuestProgress 记录玩家任务与成就进度，主键 (player_id, quest_id, period_key)。
//
// 周期任务用 period_key 区分每日/每周，成就与一次性任务使用 "once"；
// 周期切换无需定时清零，查不到新周期行即视为 0 进度。
type PlayerQuestProgress struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	QuestID   int32     `gorm:"column:quest_id;primaryKey;autoIncrement:false"`
	PeriodKey string    `gorm:"column:period_key;size:32;primaryKey"`
	Progress  int32     `gorm:"column:progress"`
	Claimed   bool      `gorm:"column:claimed"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerQuestProgress) TableName() string { return "player_quest_progress" }

// PlayerGuide 记录玩家当前已完成的新手引导步骤。
type PlayerGuide struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	Step      int32     `gorm:"column:step"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (PlayerGuide) TableName() string { return "player_guide" }

// PlayerEventLedger 是玩家事件消费去重表，主键 (player_id, event_id)。
//
// 消息队列至少一次投递，仅依赖 Redis 可能在故障/过期后重复计数；
// 事件去重与进度累计放在同一 DB 事务，保证“记了事件就一定更新了进度”。
type PlayerEventLedger struct {
	PlayerID  int64     `gorm:"column:player_id;primaryKey;autoIncrement:false"`
	EventID   string    `gorm:"column:event_id;size:128;primaryKey"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName 指定表名。
func (PlayerEventLedger) TableName() string { return "player_event_ledger" }
