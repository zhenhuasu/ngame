// Package model 定义 config 服务的持久化模型。
package model

import "time"

// StageConfig 是关卡配置表，ConfigJSON 存 engine.Config 的 JSON。
// 该表保存每个关卡的最新版本，用于快速下发当前配置。
type StageConfig struct {
	StageID    int32     `gorm:"primaryKey;autoIncrement:false"`
	Version    int32     `gorm:"column:version"`
	ConfigJSON string    `gorm:"column:config_json;type:text"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageConfig) TableName() string { return "stage_config" }

// StageConfigVersion 保存关卡配置的历史版本快照。
//
// 战斗开局会锁定配置版本，结算时按该版本重放；如果配置热更新后只保留最新版本，
// 老战斗将无法复现权威结果。因此每次配置写入都保留一份不可变版本记录。
type StageConfigVersion struct {
	StageID    int32     `gorm:"primaryKey;autoIncrement:false"`
	Version    int32     `gorm:"primaryKey;autoIncrement:false"`
	ConfigJSON string    `gorm:"column:config_json;type:text"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageConfigVersion) TableName() string { return "stage_config_version" }

// StageMeta 是关卡目录与奖励元数据（global keyspace）。
//
// 战斗配置仍由 stage_config/stage_config_version 保存，本表只描述章节排序、
// 解锁条件与奖励，避免把运营元数据混入确定性引擎配置导致配置版本频繁 bump。
type StageMeta struct {
	StageID              int32     `gorm:"column:stage_id;primaryKey;autoIncrement:false"`
	Name                 string    `gorm:"column:name;size:128"`
	ChapterID            int32     `gorm:"column:chapter_id"`
	ChapterName          string    `gorm:"column:chapter_name;size:128"`
	ChapterOrder         int32     `gorm:"column:chapter_order"`
	StageOrder           int32     `gorm:"column:stage_order"`
	UnlockPrevStageID    int32     `gorm:"column:unlock_prev_stage_id"`
	UnlockPrevStars      int32     `gorm:"column:unlock_prev_stars"`
	FirstClearRewardJSON string    `gorm:"column:first_clear_reward_json;type:text"`
	StarRewardsJSON      string    `gorm:"column:star_rewards_json;type:text"`
	Enabled              bool      `gorm:"column:enabled"`
	UpdatedAt            time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (StageMeta) TableName() string { return "stage_meta" }

// TowerLevelConfig 是防御塔局外升级配置（global keyspace）。
//
// 成长参数使用万分比整数与 tick 整数，保证引擎重放的确定性。
type TowerLevelConfig struct {
	TowerID                int32     `gorm:"column:tower_id;primaryKey;autoIncrement:false"`
	MaxLevel               int32     `gorm:"column:max_level"`
	UnlockCost             int64     `gorm:"column:unlock_cost"`
	UnlockCurrency         string    `gorm:"column:unlock_currency;size:32"`
	UpgradeCostBase        int64     `gorm:"column:upgrade_cost_base"`
	UpgradeCostStep        int64     `gorm:"column:upgrade_cost_step"`
	UpgradeCurrency        string    `gorm:"column:upgrade_currency;size:32"`
	DamageGrowthBP         int64     `gorm:"column:damage_growth_bp"`
	RangeGrowthBP          int64     `gorm:"column:range_growth_bp"`
	IntervalReductionTicks int32     `gorm:"column:interval_reduction_ticks"`
	UpdatedAt              time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (TowerLevelConfig) TableName() string { return "tower_level_config" }

// ShopProduct 是虚拟商店商品配置（global keyspace）。
//
// price 与 reward_json 在下单时快照到 shop_order，后续调整商品配置不影响已下单订单。
type ShopProduct struct {
	ProductID   string    `gorm:"column:product_id;primaryKey;size:64"`
	Name        string    `gorm:"column:name;size:128"`
	Description string    `gorm:"column:description;size:255"`
	Currency    string    `gorm:"column:currency;size:16"`
	Price       int64     `gorm:"column:price"`
	RewardJSON  string    `gorm:"column:reward_json;type:text"`
	LimitType   string    `gorm:"column:limit_type;size:16"`
	LimitCount  int32     `gorm:"column:limit_count"`
	StartAt     int64     `gorm:"column:start_at"`
	EndAt       int64     `gorm:"column:end_at"`
	SortOrder   int32     `gorm:"column:sort_order"`
	Enabled     bool      `gorm:"column:enabled"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (ShopProduct) TableName() string { return "shop_product" }

// ItemConfig 是道具使用效果配置（global keyspace）。
//
// effect_json 使用与奖励一致的 JSON 结构，由 inventory.UseItem 权威解析。
type ItemConfig struct {
	ItemID      int32     `gorm:"column:item_id;primaryKey;autoIncrement:false"`
	Name        string    `gorm:"column:name;size:128"`
	Description string    `gorm:"column:description;size:255"`
	EffectJSON  string    `gorm:"column:effect_json;type:text"`
	Enabled     bool      `gorm:"column:enabled"`
	UpdatedAt   time.Time `gorm:"column:updated_at"`
}

// TableName 指定表名。
func (ItemConfig) TableName() string { return "item_config" }
