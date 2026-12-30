package model

// 本文件定义运营配置对外发布/查看时使用的稳定 JSON 结构。
//
// 通过显式 payload 结构而不是直接序列化 GORM 模型，可以保证发布接口、
// 版本快照与历史回滚三处使用同一套字段命名，避免 GORM column tag 变化影响历史数据。
// 所有字段与 config 服务下发给客户端的 proto 字段保持 snake_case 一致。

// 支持的配置类型白名单。所有管理端发布、查询与版本记录都必须使用这些值。
const (
	ConfigTypeStage       = "stage"
	ConfigTypeStageMeta   = "stage_meta"
	ConfigTypeTowerLevel  = "tower_level"
	ConfigTypeShop        = "shop_product"
	ConfigTypeItem        = "item"
	ConfigTypeSignin      = "signin"
	ConfigTypeQuest       = "quest"
	ConfigTypeAchievement = "achievement"
	ConfigTypeGuide       = "guide"
	ConfigTypeClientVer   = "client_version"
	ConfigTypeFeatureFlag = "feature_flag"
	ConfigTypeAssist      = "assist_config"
)

// ConfigTypes 是管理端列表/校验使用的合法配置类型集合。
var ConfigTypes = []string{
	ConfigTypeStage, ConfigTypeStageMeta, ConfigTypeTowerLevel, ConfigTypeShop,
	ConfigTypeItem, ConfigTypeSignin, ConfigTypeQuest, ConfigTypeAchievement, ConfigTypeGuide,
	ConfigTypeClientVer, ConfigTypeFeatureFlag, ConfigTypeAssist,
}

// StageMetaPayload 是关卡目录元数据的发布 JSON。
type StageMetaPayload struct {
	StageID              int32  `json:"stage_id"`
	Name                 string `json:"name"`
	ChapterID            int32  `json:"chapter_id"`
	ChapterName          string `json:"chapter_name"`
	ChapterOrder         int32  `json:"chapter_order"`
	StageOrder           int32  `json:"stage_order"`
	UnlockPrevStageID    int32  `json:"unlock_prev_stage_id"`
	UnlockPrevStars      int32  `json:"unlock_prev_stars"`
	FirstClearRewardJSON string `json:"first_clear_reward_json"`
	StarRewardsJSON      string `json:"star_rewards_json"`
	Enabled              bool   `json:"enabled"`
}

// TowerLevelPayload 是防御塔局外升级配置的发布 JSON。
type TowerLevelPayload struct {
	TowerID                int32  `json:"tower_id"`
	MaxLevel               int32  `json:"max_level"`
	UnlockCost             int64  `json:"unlock_cost"`
	UnlockCurrency         string `json:"unlock_currency"`
	UpgradeCostBase        int64  `json:"upgrade_cost_base"`
	UpgradeCostStep        int64  `json:"upgrade_cost_step"`
	UpgradeCurrency        string `json:"upgrade_currency"`
	DamageGrowthBP         int64  `json:"damage_growth_bp"`
	RangeGrowthBP          int64  `json:"range_growth_bp"`
	IntervalReductionTicks int32  `json:"interval_reduction_ticks"`
}

// ShopProductPayload 是虚拟商店商品配置的发布 JSON。
type ShopProductPayload struct {
	ProductID   string `json:"product_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Currency    string `json:"currency"`
	Price       int64  `json:"price"`
	RewardJSON  string `json:"reward_json"`
	LimitType   string `json:"limit_type"`
	LimitCount  int32  `json:"limit_count"`
	StartAt     int64  `json:"start_at"`
	EndAt       int64  `json:"end_at"`
	SortOrder   int32  `json:"sort_order"`
	Enabled     bool   `json:"enabled"`
}

// ItemPayload 是道具效果配置的发布 JSON。
type ItemPayload struct {
	ItemID      int32  `json:"item_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	EffectJSON  string `json:"effect_json"`
	Enabled     bool   `json:"enabled"`
}

// SigninPayload 是签到配置的发布 JSON。
type SigninPayload struct {
	CycleDays         int32  `json:"cycle_days"`
	DailyRewardsJSON  string `json:"daily_rewards_json"`
	StreakRewardsJSON string `json:"streak_rewards_json"`
	Timezone          string `json:"timezone"`
	Enabled           bool   `json:"enabled"`
}

// QuestPayload 是任务配置的发布 JSON。
type QuestPayload struct {
	QuestID     int32  `json:"quest_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
	Target      int32  `json:"target"`
	Period      string `json:"period"`
	RewardJSON  string `json:"reward_json"`
	Jump        string `json:"jump"`
	SortOrder   int32  `json:"sort_order"`
	Enabled     bool   `json:"enabled"`
}

// AchievementPayload 是成就配置的发布 JSON。
type AchievementPayload struct {
	AchievementID int32  `json:"achievement_id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Type          string `json:"type"`
	Target        int32  `json:"target"`
	RewardJSON    string `json:"reward_json"`
	Jump          string `json:"jump"`
	SortOrder     int32  `json:"sort_order"`
	Enabled       bool   `json:"enabled"`
}

// GuidePayload 是新手引导步骤的发布 JSON。
type GuidePayload struct {
	Step        int32  `json:"step"`
	Title       string `json:"title"`
	Description string `json:"description"`
	RewardJSON  string `json:"reward_json"`
	Enabled     bool   `json:"enabled"`
}

// StageMetaToPayload 将目录模型转换为稳定发布结构。
func StageMetaToPayload(m StageMeta) StageMetaPayload {
	return StageMetaPayload{
		StageID: m.StageID, Name: m.Name, ChapterID: m.ChapterID, ChapterName: m.ChapterName,
		ChapterOrder: m.ChapterOrder, StageOrder: m.StageOrder,
		UnlockPrevStageID: m.UnlockPrevStageID, UnlockPrevStars: m.UnlockPrevStars,
		FirstClearRewardJSON: m.FirstClearRewardJSON, StarRewardsJSON: m.StarRewardsJSON, Enabled: m.Enabled,
	}
}

// TowerLevelToPayload 将塔升级模型转换为稳定发布结构。
func TowerLevelToPayload(m TowerLevelConfig) TowerLevelPayload {
	return TowerLevelPayload{
		TowerID: m.TowerID, MaxLevel: m.MaxLevel, UnlockCost: m.UnlockCost, UnlockCurrency: m.UnlockCurrency,
		UpgradeCostBase: m.UpgradeCostBase, UpgradeCostStep: m.UpgradeCostStep, UpgradeCurrency: m.UpgradeCurrency,
		DamageGrowthBP: m.DamageGrowthBP, RangeGrowthBP: m.RangeGrowthBP, IntervalReductionTicks: m.IntervalReductionTicks,
	}
}

// ShopProductToPayload 将商品模型转换为稳定发布结构。
func ShopProductToPayload(m ShopProduct) ShopProductPayload {
	return ShopProductPayload{
		ProductID: m.ProductID, Name: m.Name, Description: m.Description, Currency: m.Currency,
		Price: m.Price, RewardJSON: m.RewardJSON, LimitType: m.LimitType, LimitCount: m.LimitCount,
		StartAt: m.StartAt, EndAt: m.EndAt, SortOrder: m.SortOrder, Enabled: m.Enabled,
	}
}

// ItemToPayload 将道具模型转换为稳定发布结构。
func ItemToPayload(m ItemConfig) ItemPayload {
	return ItemPayload{
		ItemID: m.ItemID, Name: m.Name, Description: m.Description, EffectJSON: m.EffectJSON, Enabled: m.Enabled,
	}
}

// SigninToPayload 将签到模型转换为稳定发布结构。
func SigninToPayload(m SigninConfig) SigninPayload {
	return SigninPayload{
		CycleDays: m.CycleDays, DailyRewardsJSON: m.DailyRewardsJSON, StreakRewardsJSON: m.StreakRewardsJSON,
		Timezone: m.Timezone, Enabled: m.Enabled,
	}
}

// QuestToPayload 将任务模型转换为稳定发布结构。
func QuestToPayload(m QuestConfig) QuestPayload {
	return QuestPayload{
		QuestID: m.QuestID, Name: m.Name, Description: m.Description, Type: m.Type, Target: m.Target,
		Period: m.Period, RewardJSON: m.RewardJSON, Jump: m.Jump, SortOrder: m.SortOrder, Enabled: m.Enabled,
	}
}

// AchievementToPayload 将成就模型转换为稳定发布结构。
func AchievementToPayload(m AchievementConfig) AchievementPayload {
	return AchievementPayload{
		AchievementID: m.AchievementID, Name: m.Name, Description: m.Description, Type: m.Type,
		Target: m.Target, RewardJSON: m.RewardJSON, Jump: m.Jump, SortOrder: m.SortOrder, Enabled: m.Enabled,
	}
}

// GuideToPayload 将引导步骤模型转换为稳定发布结构。
func GuideToPayload(m GuideConfig) GuidePayload {
	return GuidePayload{
		Step: m.Step, Title: m.Title, Description: m.Description, RewardJSON: m.RewardJSON, Enabled: m.Enabled,
	}
}

// ClientVersionPayload 是客户端版本强更配置的发布 JSON。
//
// platform 与 config_key 一致（all/android/ios）；min_version 为允许的最低版本，
// force_update 为 true 时低于 latest_version 的客户端也会被要求强更。
type ClientVersionPayload struct {
	Platform      string `json:"platform"`
	MinVersion    string `json:"min_version"`
	LatestVersion string `json:"latest_version"`
	ForceUpdate   bool   `json:"force_update"`
	DownloadURL   string `json:"download_url"`
	Announcement  string `json:"announcement"`
}

// FeatureFlagPayload 是功能开关灰度配置的发布 JSON。
//
// regions 为空表示不限 Region；whitelist_player_ids 命中时不看百分比直接开启；
// percentage 为 0~100，使用 name + player_id 的确定性哈希判定，保证多实例结果一致。
type FeatureFlagPayload struct {
	Enabled            bool     `json:"enabled"`
	Regions            []string `json:"regions"`
	WhitelistPlayerIDs []int64  `json:"whitelist_player_ids"`
	Percentage         int32    `json:"percentage"`
	Description        string   `json:"description"`
}

// AssistConfigPayload 是助战玩法的发布 JSON。
//
// allowed_stage_ids / allowed_tower_ids 为空分别表示不限制关卡/塔；
// max_tower_level 与 daily_limit 由服务端强制校验，客户端传入的借用塔等级会被截断到上限。
type AssistConfigPayload struct {
	Enabled         bool    `json:"enabled"`
	AllowedStageIDs []int32 `json:"allowed_stage_ids"`
	AllowedTowerIDs []int32 `json:"allowed_tower_ids"`
	MaxTowerLevel   int32   `json:"max_tower_level"`
	DailyLimit      int32   `json:"daily_limit"`
}
