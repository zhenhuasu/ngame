// Package model 定义 config 服务中留存类配置的持久化模型。
//
// 签到、任务、成就与引导配置均位于 global keyspace：读多写少，
// 由 config 服务启动时全量加载到内存，避免玩家侧高频请求访问数据库。
package model

import "time"

// SigninConfig 是签到周期与奖励配置，单例表固定 id=1。
type SigninConfig struct {
	ID                int32     `gorm:"column:id;primaryKey;autoIncrement:false"`
	CycleDays         int32     `gorm:"column:cycle_days"`
	DailyRewardsJSON  string    `gorm:"column:daily_rewards_json;type:text"`
	StreakRewardsJSON string    `gorm:"column:streak_rewards_json;type:text"`
	Timezone          string    `gorm:"column:timezone;size:64"`
	Enabled           bool      `gorm:"column:enabled"`
	UpdatedAt         time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (SigninConfig) TableName() string { return "signin_config" }

// QuestConfig 是日常/周常/一次性任务配置。
//
// 任务与成就共用 player_quest_progress，因此两者的 ID 必须全局唯一，
// 由 config.Load 校验，避免不同业务进度意外写进同一行。
type QuestConfig struct {
	QuestID     int32     `gorm:"column:quest_id;primaryKey;autoIncrement:false"`
	Name        string    `gorm:"column:name;size:128"`
	Description string    `gorm:"column:description;size:255"`
	Type        string    `gorm:"column:type;size:32"`
	Target      int32     `gorm:"column:target"`
	Period      string    `gorm:"column:period;size:16"`
	RewardJSON  string    `gorm:"column:reward_json;type:text"`
	Jump        string    `gorm:"column:jump;size:128"`
	SortOrder   int32     `gorm:"column:sort_order"`
	Enabled     bool      `gorm:"column:enabled"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (QuestConfig) TableName() string { return "quest_config" }

// AchievementConfig 是一次性成就配置，进度周期固定为 once。
type AchievementConfig struct {
	AchievementID int32     `gorm:"column:achievement_id;primaryKey;autoIncrement:false"`
	Name          string    `gorm:"column:name;size:128"`
	Description   string    `gorm:"column:description;size:255"`
	Type          string    `gorm:"column:type;size:32"`
	Target        int32     `gorm:"column:target"`
	RewardJSON    string    `gorm:"column:reward_json;type:text"`
	Jump          string    `gorm:"column:jump;size:128"`
	SortOrder     int32     `gorm:"column:sort_order"`
	Enabled       bool      `gorm:"column:enabled"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (AchievementConfig) TableName() string { return "achievement_config" }

// GuideConfig 是新手引导步骤配置，按 step 升序下发。
type GuideConfig struct {
	Step        int32     `gorm:"column:step;primaryKey;autoIncrement:false"`
	Title       string    `gorm:"column:title;size:128"`
	Description string    `gorm:"column:description;size:255"`
	RewardJSON  string    `gorm:"column:reward_json;type:text"`
	Enabled     bool      `gorm:"column:enabled"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (GuideConfig) TableName() string { return "guide_config" }
