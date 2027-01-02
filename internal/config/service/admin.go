package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/engine"
	"ngame/internal/config/model"
	"ngame/internal/config/repo"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/reward"
	"ngame/pkg/version"
)

const (
	// configListDefaultLimit / configListMaxLimit 限制配置列表与版本列表分页条数。
	configListDefaultLimit = 100
	configListMaxLimit     = 200
	// maxConfigJSONBytes 限制单次发布的配置体积，避免超大 JSON 写入与广播拖垮实例。
	maxConfigJSONBytes = 256 * 1024
)

// normalizeConfigType 把对外类型名归一化为白名单常量，兼容带 _config 后缀的旧称。
func normalizeConfigType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stage", "stage_config":
		return model.ConfigTypeStage, true
	case "stage_meta":
		return model.ConfigTypeStageMeta, true
	case "tower", "tower_level", "tower_level_config":
		return model.ConfigTypeTowerLevel, true
	case "shop", "shop_product":
		return model.ConfigTypeShop, true
	case "item", "item_config":
		return model.ConfigTypeItem, true
	case "signin", "signin_config":
		return model.ConfigTypeSignin, true
	case "quest", "quest_config":
		return model.ConfigTypeQuest, true
	case "achievement", "achievement_config":
		return model.ConfigTypeAchievement, true
	case "guide", "guide_config":
		return model.ConfigTypeGuide, true
	case "client_version", "client_version_config":
		return model.ConfigTypeClientVer, true
	case "feature_flag", "feature_flag_config":
		return model.ConfigTypeFeatureFlag, true
	case "assist_config", "assist":
		return model.ConfigTypeAssist, true
	default:
		return "", false
	}
}

// normalizeConfigKey 校验配置主键合法性；数字主键必须是正整数且不超过 int32。
func normalizeConfigKey(configType, rawKey string) (string, int32, error) {
	key := strings.TrimSpace(rawKey)
	if key == "" || len(key) > 64 {
		return "", 0, status.Error(codes.InvalidArgument, "config_key required and must be <= 64 bytes")
	}
	if configType == model.ConfigTypeClientVer {
		key = strings.ToLower(key)
		switch key {
		case "all", "android", "ios":
			return key, 0, nil
		default:
			return "", 0, status.Error(codes.InvalidArgument, "client_version config_key must be all/android/ios")
		}
	}
	if configType == model.ConfigTypeFeatureFlag {
		if !validFeatureFlagKey(key) {
			return "", 0, status.Error(codes.InvalidArgument, "feature_flag config_key must be [A-Za-z0-9_.-] and <= 64 bytes")
		}
		return key, 0, nil
	}
	if configType == model.ConfigTypeAssist {
		if key != "default" && key != "1" {
			return "", 0, status.Error(codes.InvalidArgument, "assist_config config_key must be default")
		}
		return "default", 0, nil
	}
	numeric := configType == model.ConfigTypeStage || configType == model.ConfigTypeStageMeta ||
		configType == model.ConfigTypeTowerLevel || configType == model.ConfigTypeItem ||
		configType == model.ConfigTypeQuest || configType == model.ConfigTypeAchievement ||
		configType == model.ConfigTypeGuide
	if !numeric {
		return key, 0, nil
	}
	id, err := strconv.ParseInt(key, 10, 32)
	if err != nil || id <= 0 {
		return "", 0, status.Error(codes.InvalidArgument, "config_key must be a positive integer for this config_type")
	}
	return strconv.FormatInt(id, 10), int32(id), nil
}

// validFeatureFlagKey 限制开关名为字母/数字/下划线/点/连字符，避免指标或日志注入。
func validFeatureFlagKey(key string) bool {
	if key == "" || len(key) > 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '.' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// ConfigEntryFromStage 将关卡配置转换为管理端条目。
func configEntryStage(stageID, version int32, content string, updatedAt time.Time) *configv1.ConfigEntry {
	return &configv1.ConfigEntry{
		ConfigType: model.ConfigTypeStage,
		ConfigKey:  strconv.FormatInt(int64(stageID), 10),
		Version:    version,
		ConfigJson: content,
		UpdatedAt:  updatedAt.Unix(),
	}
}

// entryFromVersion 将通用版本快照转换为管理端条目。
func entryFromVersion(v model.ConfigVersion) *configv1.ConfigEntry {
	return &configv1.ConfigEntry{
		ConfigType: v.ConfigType,
		ConfigKey:  v.ConfigKey,
		Version:    v.Version,
		ConfigJson: v.ContentJSON,
		UpdatedAt:  v.CreatedAt.Unix(),
	}
}

// validateAndBuildPayload 解析并校验配置 JSON，返回规范化后的 JSON 与待写入的 GORM 行。
//
// 对关卡类型不在这里写最终版本号：版本号由 repo.PublishStage 在事务内分配，
// 通过返回的 build 回调在拿到版本号后重新序列化 engine.Config。
func (s *Service) buildPublishContent(
	configType, key string,
	keyNum int32,
	rawJSON string,
) (func(version int32) (string, any, error), func(version int32) (any, error), error) {
	if len(rawJSON) == 0 || len(rawJSON) > maxConfigJSONBytes {
		return nil, nil, status.Error(codes.InvalidArgument, "config_json required and must be <= 256KB")
	}
	if !json.Valid([]byte(rawJSON)) {
		return nil, nil, status.Error(codes.InvalidArgument, "invalid config_json")
	}
	switch configType {
	case model.ConfigTypeStage:
		var cfg engine.Config
		if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid stage config: "+err.Error())
		}
		if cfg.StageID != keyNum {
			return nil, nil, status.Error(codes.InvalidArgument, "stage_id must match config_key")
		}
		if err := cfg.Validate(); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid stage config: "+err.Error())
		}
		build := func(version int32) (string, any, error) {
			cfg.Version = int(version)
			b, err := json.Marshal(cfg)
			if err != nil {
				return "", nil, err
			}
			return string(b), nil, nil
		}
		// 关卡版本表与当前表结构不同，单独返回一个只生成内容的闭包由 PublishStage 使用。
		stageBuild := func(version int32) (string, error) {
			content, _, err := build(version)
			return content, err
		}
		return build, func(version int32) (any, error) { return stageBuild(version) }, nil
	case model.ConfigTypeStageMeta:
		var p model.StageMetaPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid stage_meta config: "+err.Error())
		}
		if p.StageID != keyNum || p.StageID <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "stage_id must match config_key")
		}
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 128 || len(p.ChapterName) > 128 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid stage_meta name")
		}
		if _, err := reward.ParseMap(p.FirstClearRewardJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid first_clear_reward_json: "+err.Error())
		}
		if _, err := reward.ParseMap(p.StarRewardsJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid star_rewards_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.StageMeta{
				StageID: p.StageID, Name: p.Name, ChapterID: p.ChapterID, ChapterName: p.ChapterName,
				ChapterOrder: p.ChapterOrder, StageOrder: p.StageOrder,
				UnlockPrevStageID: p.UnlockPrevStageID, UnlockPrevStars: p.UnlockPrevStars,
				FirstClearRewardJSON: p.FirstClearRewardJSON, StarRewardsJSON: p.StarRewardsJSON,
				Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeTowerLevel:
		var p model.TowerLevelPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid tower_level config: "+err.Error())
		}
		if p.TowerID != keyNum || p.TowerID <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "tower_id must match config_key")
		}
		if p.MaxLevel <= 0 || p.MaxLevel > 1000 || p.UnlockCost < 0 || p.UpgradeCostBase < 0 || p.UpgradeCostStep < 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid tower_level numbers")
		}
		if !validCurrency(p.UnlockCurrency) || !validCurrency(p.UpgradeCurrency) {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid tower currency")
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.TowerLevelConfig{
				TowerID: p.TowerID, MaxLevel: p.MaxLevel, UnlockCost: p.UnlockCost,
				UnlockCurrency: p.UnlockCurrency, UpgradeCostBase: p.UpgradeCostBase,
				UpgradeCostStep: p.UpgradeCostStep, UpgradeCurrency: p.UpgradeCurrency,
				DamageGrowthBP: p.DamageGrowthBP, RangeGrowthBP: p.RangeGrowthBP,
				IntervalReductionTicks: p.IntervalReductionTicks, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeShop:
		var p model.ShopProductPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid shop_product config: "+err.Error())
		}
		if p.ProductID == "" || p.ProductID != key {
			return nil, nil, status.Error(codes.InvalidArgument, "product_id must match config_key")
		}
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 128 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid product name")
		}
		if p.Price < 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "price must be non-negative")
		}
		if p.Price > 0 && !validCurrency(p.Currency) {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid product currency")
		}
		switch strings.ToLower(strings.TrimSpace(p.LimitType)) {
		case "", "none", "daily", "weekly", "permanent":
		default:
			return nil, nil, status.Error(codes.InvalidArgument, "invalid limit_type")
		}
		if p.LimitCount < 0 || p.StartAt < 0 || p.EndAt < 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid product time/limit")
		}
		if p.StartAt > 0 && p.EndAt > 0 && p.EndAt <= p.StartAt {
			return nil, nil, status.Error(codes.InvalidArgument, "end_at must be greater than start_at")
		}
		if _, err := reward.Parse(p.RewardJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid reward_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.ShopProduct{
				ProductID: p.ProductID, Name: p.Name, Description: p.Description, Currency: p.Currency,
				Price: p.Price, RewardJSON: p.RewardJSON, LimitType: strings.ToLower(strings.TrimSpace(p.LimitType)),
				LimitCount: p.LimitCount, StartAt: p.StartAt, EndAt: p.EndAt,
				SortOrder: p.SortOrder, Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeItem:
		var p model.ItemPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid item config: "+err.Error())
		}
		if p.ItemID != keyNum || p.ItemID <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "item_id must match config_key")
		}
		if strings.TrimSpace(p.Name) == "" || len(p.Name) > 128 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid item name")
		}
		if _, err := reward.Parse(p.EffectJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid effect_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.ItemConfig{
				ItemID: p.ItemID, Name: p.Name, Description: p.Description,
				EffectJSON: p.EffectJSON, Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeSignin:
		if key != "default" && key != "1" {
			return nil, nil, status.Error(codes.InvalidArgument, "signin config_key must be default")
		}
		var p model.SigninPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid signin config: "+err.Error())
		}
		if p.CycleDays <= 0 || p.CycleDays > 366 {
			return nil, nil, status.Error(codes.InvalidArgument, "cycle_days must be in [1,366]")
		}
		if _, err := reward.ParseMap(p.DailyRewardsJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid daily_rewards_json: "+err.Error())
		}
		if _, err := reward.ParseMap(p.StreakRewardsJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid streak_rewards_json: "+err.Error())
		}
		if _, err := time.LoadLocation(p.Timezone); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid timezone")
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.SigninConfig{
				ID: 1, CycleDays: p.CycleDays, DailyRewardsJSON: p.DailyRewardsJSON,
				StreakRewardsJSON: p.StreakRewardsJSON, Timezone: p.Timezone, Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeQuest:
		var p model.QuestPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid quest config: "+err.Error())
		}
		if p.QuestID != keyNum || p.QuestID <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "quest_id must match config_key")
		}
		if strings.TrimSpace(p.Name) == "" || p.Target <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid quest name/target")
		}
		switch strings.ToLower(strings.TrimSpace(p.Period)) {
		case "daily", "weekly", "once":
		default:
			return nil, nil, status.Error(codes.InvalidArgument, "period must be daily/weekly/once")
		}
		if _, err := reward.Parse(p.RewardJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid reward_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.QuestConfig{
				QuestID: p.QuestID, Name: p.Name, Description: p.Description, Type: p.Type,
				Target: p.Target, Period: strings.ToLower(strings.TrimSpace(p.Period)), RewardJSON: p.RewardJSON,
				Jump: p.Jump, SortOrder: p.SortOrder, Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeAchievement:
		var p model.AchievementPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid achievement config: "+err.Error())
		}
		if p.AchievementID != keyNum || p.AchievementID <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "achievement_id must match config_key")
		}
		if strings.TrimSpace(p.Name) == "" || p.Target <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid achievement name/target")
		}
		if _, err := reward.Parse(p.RewardJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid reward_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.AchievementConfig{
				AchievementID: p.AchievementID, Name: p.Name, Description: p.Description, Type: p.Type,
				Target: p.Target, RewardJSON: p.RewardJSON, Jump: p.Jump, SortOrder: p.SortOrder,
				Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeGuide:
		var p model.GuidePayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid guide config: "+err.Error())
		}
		if p.Step != keyNum || p.Step <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "step must match config_key")
		}
		if strings.TrimSpace(p.Title) == "" {
			return nil, nil, status.Error(codes.InvalidArgument, "guide title required")
		}
		if _, err := reward.Parse(p.RewardJSON); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid reward_json: "+err.Error())
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			row := model.GuideConfig{
				Step: p.Step, Title: p.Title, Description: p.Description,
				RewardJSON: p.RewardJSON, Enabled: p.Enabled, UpdatedAt: now,
			}
			return string(b), &row, nil
		}), nil, nil
	case model.ConfigTypeClientVer:
		var p model.ClientVersionPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid client_version config: "+err.Error())
		}
		p.Platform = strings.ToLower(strings.TrimSpace(p.Platform))
		if p.Platform == "" {
			p.Platform = key
		}
		if p.Platform != key {
			return nil, nil, status.Error(codes.InvalidArgument, "platform must match config_key")
		}
		p.MinVersion = version.Normalize(p.MinVersion)
		p.LatestVersion = version.Normalize(p.LatestVersion)
		if p.MinVersion == "" && p.LatestVersion == "" {
			return nil, nil, status.Error(codes.InvalidArgument, "min_version or latest_version required")
		}
		if p.MinVersion != "" && !version.Valid(p.MinVersion) {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid min_version")
		}
		if p.LatestVersion != "" && !version.Valid(p.LatestVersion) {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid latest_version")
		}
		if p.ForceUpdate && p.LatestVersion == "" {
			return nil, nil, status.Error(codes.InvalidArgument, "latest_version required when force_update is true")
		}
		if p.MinVersion != "" && p.LatestVersion != "" && version.Compare(p.LatestVersion, p.MinVersion) < 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "latest_version must be >= min_version")
		}
		if len(p.DownloadURL) > 512 || len(p.Announcement) > 2000 {
			return nil, nil, status.Error(codes.InvalidArgument, "download_url <= 512 and announcement <= 2000 bytes")
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			// 版本治理配置无独立当前表，当前生效值直接读取 config_version 最新版本。
			return string(b), nil, nil
		}), nil, nil
	case model.ConfigTypeFeatureFlag:
		var p model.FeatureFlagPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid feature_flag config: "+err.Error())
		}
		if p.Percentage < 0 || p.Percentage > 100 {
			return nil, nil, status.Error(codes.InvalidArgument, "percentage must be in [0,100]")
		}
		if len(p.Regions) > 50 || len(p.WhitelistPlayerIDs) > 1000 {
			return nil, nil, status.Error(codes.InvalidArgument, "too many regions or whitelist_player_ids")
		}
		regions := make([]string, 0, len(p.Regions))
		for _, r := range p.Regions {
			r = strings.TrimSpace(r)
			if r == "" || len(r) > 64 {
				return nil, nil, status.Error(codes.InvalidArgument, "invalid region in feature_flag")
			}
			regions = append(regions, r)
		}
		for _, id := range p.WhitelistPlayerIDs {
			if id <= 0 {
				return nil, nil, status.Error(codes.InvalidArgument, "whitelist_player_ids must be positive")
			}
		}
		if len(p.Description) > 512 {
			return nil, nil, status.Error(codes.InvalidArgument, "description must be <= 512 bytes")
		}
		p.Regions = regions
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			return string(b), nil, nil
		}), nil, nil
	case model.ConfigTypeAssist:
		var p model.AssistConfigPayload
		if err := json.Unmarshal([]byte(rawJSON), &p); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, "invalid assist_config: "+err.Error())
		}
		if p.MaxTowerLevel < 0 || p.MaxTowerLevel > 1000 {
			return nil, nil, status.Error(codes.InvalidArgument, "max_tower_level must be in [0,1000]")
		}
		if p.DailyLimit < 0 || p.DailyLimit > 1000 {
			return nil, nil, status.Error(codes.InvalidArgument, "daily_limit must be in [0,1000]")
		}
		if len(p.AllowedStageIDs) > 500 || len(p.AllowedTowerIDs) > 500 {
			return nil, nil, status.Error(codes.InvalidArgument, "too many allowed_stage_ids or allowed_tower_ids")
		}
		for _, id := range p.AllowedStageIDs {
			if id <= 0 {
				return nil, nil, status.Error(codes.InvalidArgument, "allowed_stage_ids must be positive")
			}
		}
		for _, id := range p.AllowedTowerIDs {
			if id <= 0 {
				return nil, nil, status.Error(codes.InvalidArgument, "allowed_tower_ids must be positive")
			}
		}
		if p.Enabled && p.MaxTowerLevel <= 0 {
			return nil, nil, status.Error(codes.InvalidArgument, "max_tower_level must be positive when enabled")
		}
		return genericBuild(func(version int32, now time.Time) (string, any, error) {
			b, err := json.Marshal(p)
			if err != nil {
				return "", nil, err
			}
			return string(b), nil, nil
		}), nil, nil
	default:
		return nil, nil, status.Error(codes.InvalidArgument, "unsupported config_type")
	}
}

// genericBuild 把 (version, now) 构造闭包适配为服务内部统一签名。
func genericBuild(fn func(version int32, now time.Time) (string, any, error)) func(version int32) (string, any, error) {
	return func(version int32) (string, any, error) { return fn(version, time.Now()) }
}

// validCurrency 校验币种是否在业务允许范围内。
func validCurrency(s string) bool {
	return strings.EqualFold(strings.TrimSpace(s), "gold") || strings.EqualFold(strings.TrimSpace(s), "diamond")
}

// ListConfigs 列出当前生效配置（可按类型过滤），按类型与主键稳定排序。
func (s *Service) ListConfigs(ctx context.Context, req *configv1.AdminListConfigsRequest) (*configv1.AdminListConfigsReply, error) {
	configType := ""
	if raw := strings.TrimSpace(req.GetConfigType()); raw != "" {
		t, ok := normalizeConfigType(raw)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "unsupported config_type")
		}
		configType = t
	}
	entries, err := s.listCurrentEntries(ctx, configType)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list configs failed", err)
	}
	offset := int(req.GetOffset())
	if offset < 0 {
		return nil, status.Error(codes.InvalidArgument, "offset must be non-negative")
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = configListDefaultLimit
	}
	if limit > configListMaxLimit {
		limit = configListMaxLimit
	}
	if offset >= len(entries) {
		return &configv1.AdminListConfigsReply{}, nil
	}
	entries = entries[offset:]
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return &configv1.AdminListConfigsReply{Entries: entries}, nil
}

// listCurrentEntries 读取当前生效表并补齐当前版本号。
func (s *Service) listCurrentEntries(ctx context.Context, filter string) ([]*configv1.ConfigEntry, error) {
	all := make([]*configv1.ConfigEntry, 0)
	include := func(t string) bool { return filter == "" || filter == t }
	if include(model.ConfigTypeStage) {
		rows, err := s.repo.ListAll(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			all = append(all, configEntryStage(r.StageID, r.Version, r.ConfigJSON, r.UpdatedAt))
		}
	}
	if include(model.ConfigTypeStageMeta) {
		rows, err := s.repo.ListStageMetas(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.StageMetaToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeStageMeta, strconv.Itoa(int(r.StageID)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeStageMeta,
				ConfigKey: strconv.Itoa(int(r.StageID)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeTowerLevel) {
		rows, err := s.repo.ListTowerLevels(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.TowerLevelToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeTowerLevel, strconv.Itoa(int(r.TowerID)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeTowerLevel,
				ConfigKey: strconv.Itoa(int(r.TowerID)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeShop) {
		rows, err := s.repo.ListShopProducts(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.ShopProductToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeShop, r.ProductID)
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeShop,
				ConfigKey: r.ProductID, Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeItem) {
		rows, err := s.repo.ListItemConfigs(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.ItemToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeItem, strconv.Itoa(int(r.ItemID)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeItem,
				ConfigKey: strconv.Itoa(int(r.ItemID)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeSignin) {
		row, err := s.repo.GetSigninConfig(ctx)
		if err != nil {
			return nil, err
		}
		if row != nil {
			content, _ := json.Marshal(model.SigninToPayload(*row))
			ver, err := s.currentVersion(ctx, model.ConfigTypeSignin, "default")
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeSignin,
				ConfigKey: "default", Version: ver, ConfigJson: string(content), UpdatedAt: row.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeQuest) {
		rows, err := s.repo.ListQuests(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.QuestToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeQuest, strconv.Itoa(int(r.QuestID)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeQuest,
				ConfigKey: strconv.Itoa(int(r.QuestID)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeAchievement) {
		rows, err := s.repo.ListAchievements(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.AchievementToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeAchievement, strconv.Itoa(int(r.AchievementID)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeAchievement,
				ConfigKey: strconv.Itoa(int(r.AchievementID)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	if include(model.ConfigTypeGuide) {
		rows, err := s.repo.ListGuideConfigs(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			content, _ := json.Marshal(model.GuideToPayload(r))
			ver, err := s.currentVersion(ctx, model.ConfigTypeGuide, strconv.Itoa(int(r.Step)))
			if err != nil {
				return nil, err
			}
			all = append(all, &configv1.ConfigEntry{ConfigType: model.ConfigTypeGuide,
				ConfigKey: strconv.Itoa(int(r.Step)), Version: ver, ConfigJson: string(content), UpdatedAt: r.UpdatedAt.Unix()})
		}
	}
	// 版本治理配置没有独立当前表，直接以最新版本快照作为当前生效配置。
	// assist_config 同属版本化配置，必须一并纳入，否则管理端查询会误报未配置并导致发布版本冲突。
	for _, governanceType := range []string{model.ConfigTypeClientVer, model.ConfigTypeFeatureFlag, model.ConfigTypeAssist} {
		if !include(governanceType) {
			continue
		}
		rows, err := s.repo.ListLatestConfigVersions(ctx, governanceType)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			all = append(all, entryFromVersion(r))
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].GetConfigType() != all[j].GetConfigType() {
			return all[i].GetConfigType() < all[j].GetConfigType()
		}
		return all[i].GetConfigKey() < all[j].GetConfigKey()
	})
	return all, nil
}

// currentVersion 返回某个配置项当前版本：关卡读取 stage_config.version，其余读取最大快照版本。
func (s *Service) currentVersion(ctx context.Context, configType, key string) (int32, error) {
	if configType == model.ConfigTypeStage {
		id, err := strconv.Atoi(key)
		if err != nil {
			return 0, err
		}
		var row model.StageConfig
		err = s.repo.DB().WithContext(ctx).Where("stage_id = ?", id).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		return row.Version, nil
	}
	return s.repo.CurrentConfigVersion(ctx, configType, key)
}

// GetConfig 查询单个配置项的当前生效内容。
func (s *Service) GetConfig(ctx context.Context, req *configv1.AdminGetConfigRequest) (*configv1.ConfigEntry, error) {
	t, ok := normalizeConfigType(req.GetConfigType())
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unsupported config_type")
	}
	key, _, err := normalizeConfigKey(t, req.GetConfigKey())
	if err != nil {
		return nil, err
	}
	entries, err := s.listCurrentEntries(ctx, t)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load config failed", err)
	}
	// ListConfigs 已按类型读取当前表；这里匹配主键避免为每种类型再写一套查询。
	for _, e := range entries {
		if e.GetConfigKey() == key || (t == model.ConfigTypeSignin && e.GetConfigKey() == "default" && (key == "1" || key == "default")) {
			return e, nil
		}
	}
	return nil, status.Error(codes.NotFound, "config not found")
}

// ListConfigVersions 按版本倒序返回配置历史快照，支持 before_version 游标分页。
func (s *Service) ListConfigVersions(ctx context.Context, req *configv1.AdminListConfigVersionsRequest) (*configv1.AdminListConfigVersionsReply, error) {
	t, ok := normalizeConfigType(req.GetConfigType())
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unsupported config_type")
	}
	key, num, err := normalizeConfigKey(t, req.GetConfigKey())
	if err != nil {
		return nil, err
	}
	if req.GetBeforeVersion() < 0 {
		return nil, status.Error(codes.InvalidArgument, "before_version must be non-negative")
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 50
	}
	if limit > configListMaxLimit {
		limit = configListMaxLimit
	}
	reply := &configv1.AdminListConfigVersionsReply{}
	if t == model.ConfigTypeStage {
		rows, err := s.repo.ListStageVersions(ctx, num, req.GetBeforeVersion(), limit)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "list stage versions failed", err)
		}
		for _, r := range rows {
			reply.Entries = append(reply.Entries, configEntryStage(r.StageID, r.Version, r.ConfigJSON, r.UpdatedAt))
		}
		return reply, nil
	}
	if t == model.ConfigTypeSignin && key == "1" {
		key = "default"
	}
	rows, err := s.repo.ListGenericVersions(ctx, t, key, req.GetBeforeVersion(), limit)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list config versions failed", err)
	}
	for _, r := range rows {
		reply.Entries = append(reply.Entries, entryFromVersion(r))
	}
	return reply, nil
}

// PublishConfig 校验并发布新配置版本；成功后立即刷新本实例内存缓存，其他副本通过发布流水增量重载。
func (s *Service) PublishConfig(ctx context.Context, req *configv1.AdminPublishConfigRequest) (*configv1.ConfigEntry, error) {
	return s.publishConfig(ctx, req.GetConfigType(), req.GetConfigKey(), req.GetConfigJson(),
		req.GetExpectedVersion(), "publish", req.GetOperator(), req.GetApprovalId(), req.GetReason(), req.GetRequestId())
}

// RollbackConfig 将历史版本内容复制为新版本发布，不修改或删除旧快照，保证历史战斗仍可重放。
func (s *Service) RollbackConfig(ctx context.Context, req *configv1.AdminRollbackConfigRequest) (*configv1.ConfigEntry, error) {
	t, ok := normalizeConfigType(req.GetConfigType())
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unsupported config_type")
	}
	key, num, err := normalizeConfigKey(t, req.GetConfigKey())
	if err != nil {
		return nil, err
	}
	if req.GetTargetVersion() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "target_version must be positive")
	}
	var content string
	if t == model.ConfigTypeStage {
		row, err := s.repo.GetStageVersion(ctx, num, req.GetTargetVersion())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "load stage version failed", err)
		}
		if row == nil {
			return nil, status.Error(codes.NotFound, "target version not found")
		}
		content = row.ConfigJSON
		// 需要把源版本号改回新版本号在 publish 中完成，先解析校验 stage_id 一致。
		var cfg engine.Config
		if err := json.Unmarshal([]byte(content), &cfg); err != nil || cfg.StageID != num {
			if err == nil {
				err = fmt.Errorf("stage_id mismatch: want=%d got=%d", num, cfg.StageID)
			}
			return nil, errs.Internal(ctx, s.logger, "stored stage version is corrupted", err)
		}
	} else {
		if t == model.ConfigTypeSignin && key == "1" {
			key = "default"
		}
		row, err := s.repo.GetConfigVersion(ctx, t, key, req.GetTargetVersion())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "load config version failed", err)
		}
		if row == nil {
			return nil, status.Error(codes.NotFound, "target version not found")
		}
		content = row.ContentJSON
	}
	return s.publishConfig(ctx, t, key, content, req.GetExpectedVersion(), "rollback",
		req.GetOperator(), req.GetApprovalId(), req.GetReason(), req.GetRequestId())
}

// publishConfig 复用发布与回滚的校验、事务写版本与热刷新流程。
func (s *Service) publishConfig(ctx context.Context, rawType, rawKey, rawJSON string,
	expectedVersion int32, action, operator, approvalID, reason, requestID string) (*configv1.ConfigEntry, error) {
	t, ok := normalizeConfigType(rawType)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unsupported config_type")
	}
	key, num, err := normalizeConfigKey(t, rawKey)
	if err != nil {
		return nil, err
	}
	if expectedVersion < 0 {
		return nil, status.Error(codes.InvalidArgument, "expected_version must be non-negative")
	}
	if t == model.ConfigTypeSignin && key == "1" {
		key = "default"
	}
	if action == "rollback" && rawJSON == "" {
		return nil, errs.Internal(ctx, s.logger, "missing rollback content",
			fmt.Errorf("missing rollback content: type=%s key=%s", t, key))
	}
	build, stageContent, err := s.buildPublishContent(t, key, num, rawJSON)
	if err != nil {
		return nil, err
	}
	release := &model.ConfigRelease{
		ConfigType: t, ConfigKey: key, Action: action,
		Operator: strings.TrimSpace(operator), ApprovalID: strings.TrimSpace(approvalID),
		Reason: strings.TrimSpace(reason), RequestID: strings.TrimSpace(requestID),
	}
	var entry *configv1.ConfigEntry
	if t == model.ConfigTypeStage {
		row, err := s.repo.PublishStage(ctx, num, expectedVersion, release, func(version int32) (string, error) {
			content, _, cerr := build(version)
			return content, cerr
		})
		if errors.Is(err, repo.ErrVersionConflict) {
			return nil, status.Error(codes.Aborted, "config version conflict")
		}
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "publish config failed", err)
		}
		entry = configEntryStage(row.StageID, row.Version, row.ConfigJSON, row.UpdatedAt)
	} else {
		_ = stageContent
		ver, err := s.repo.PublishGeneric(ctx, t, key, expectedVersion, release, build)
		if errors.Is(err, repo.ErrVersionConflict) {
			return nil, status.Error(codes.Aborted, "config version conflict")
		}
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "publish config failed", err)
		}
		entry = entryFromVersion(*ver)
	}
	// 发布事务已提交；本实例立即重载，多副本由 RunReloader 依据 config_release 增量刷新。
	if err := s.Load(ctx); err != nil {
		s.logger.Error("reload config after publish failed", zap.String("type", t), zap.String("key", key), zap.Error(err))
	}
	return entry, nil
}

// EnsureVersionBaseline 为存量配置回填 version=1 的版本快照，使历史配置可查询、可回滚。
//
// 回填幂等且不覆盖已存在快照；关卡表继续使用 stage_config_version，其余类型写 config_version。
func (s *Service) EnsureVersionBaseline(ctx context.Context) error {
	stages, err := s.repo.ListAll(ctx)
	if err != nil {
		return err
	}
	for _, st := range stages {
		if err := s.repo.DB().WithContext(ctx).Clauses(onConflictDoNothing()).Create(&model.StageConfigVersion{
			StageID: st.StageID, Version: st.Version, ConfigJSON: st.ConfigJSON, UpdatedAt: st.UpdatedAt,
		}).Error; err != nil {
			return err
		}
	}
	generic := map[string]bool{}
	add := func(t, k, content string, updatedAt time.Time) {
		generic[t+"|"+k] = true
		ver, err := s.repo.CurrentConfigVersion(ctx, t, k)
		if err == nil && ver == 0 {
			_ = s.repo.UpsertConfigVersion(ctx, &model.ConfigVersion{
				ConfigType: t, ConfigKey: k, Version: 1, ContentJSON: content,
				Operator: "baseline", Reason: "initial baseline", CreatedAt: updatedAt,
			})
		}
	}
	if metas, err := s.repo.ListStageMetas(ctx); err == nil {
		for _, r := range metas {
			b, _ := json.Marshal(model.StageMetaToPayload(r))
			add(model.ConfigTypeStageMeta, strconv.Itoa(int(r.StageID)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if towers, err := s.repo.ListTowerLevels(ctx); err == nil {
		for _, r := range towers {
			b, _ := json.Marshal(model.TowerLevelToPayload(r))
			add(model.ConfigTypeTowerLevel, strconv.Itoa(int(r.TowerID)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if products, err := s.repo.ListShopProducts(ctx); err == nil {
		for _, r := range products {
			b, _ := json.Marshal(model.ShopProductToPayload(r))
			add(model.ConfigTypeShop, r.ProductID, string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if items, err := s.repo.ListItemConfigs(ctx); err == nil {
		for _, r := range items {
			b, _ := json.Marshal(model.ItemToPayload(r))
			add(model.ConfigTypeItem, strconv.Itoa(int(r.ItemID)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if signin, err := s.repo.GetSigninConfig(ctx); err == nil && signin != nil {
		b, _ := json.Marshal(model.SigninToPayload(*signin))
		add(model.ConfigTypeSignin, "default", string(b), signin.UpdatedAt)
	} else if err != nil {
		return err
	}
	if quests, err := s.repo.ListQuests(ctx); err == nil {
		for _, r := range quests {
			b, _ := json.Marshal(model.QuestToPayload(r))
			add(model.ConfigTypeQuest, strconv.Itoa(int(r.QuestID)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if achievements, err := s.repo.ListAchievements(ctx); err == nil {
		for _, r := range achievements {
			b, _ := json.Marshal(model.AchievementToPayload(r))
			add(model.ConfigTypeAchievement, strconv.Itoa(int(r.AchievementID)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	if guides, err := s.repo.ListGuideConfigs(ctx); err == nil {
		for _, r := range guides {
			b, _ := json.Marshal(model.GuideToPayload(r))
			add(model.ConfigTypeGuide, strconv.Itoa(int(r.Step)), string(b), r.UpdatedAt)
		}
	} else {
		return err
	}
	return nil
}

// RunReloader 周期性比较发布流水最大 ID，在其它副本发布/回滚后触发本实例重载内存缓存。
func (s *Service) RunReloader(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.ReloadOnce(ctx)
		}
	}
}

// ReloadOnce 执行一轮发布流水检查，发现新版本时重载内存缓存。
//
// 由 WorkerGroup 周期调用；返回本轮数据库/重载错误用于累计连续失败指标，
// 失败时保留旧内存缓存，下个周期继续重试。
func (s *Service) ReloadOnce(ctx context.Context) error {
	maxID, err := s.repo.MaxReleaseID(ctx)
	if err != nil {
		s.logger.Warn("check config release failed", zap.Error(err))
		return err
	}
	s.mu.RLock()
	last := s.lastReleaseID
	s.mu.RUnlock()
	if maxID <= last {
		return nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.Load(loadCtx); err != nil {
		// 重载失败保留旧内存缓存，下个周期继续重试，避免把已发布配置先清空。
		s.logger.Error("reload config on release signal failed", zap.Int64("release_id", maxID), zap.Error(err))
		return err
	}
	return nil
}

// onConflictDoNothing 返回 gorm 的忽略冲突 clause，供版本基线回填幂等写入。
func onConflictDoNothing() clause.OnConflict { return clause.OnConflict{DoNothing: true} }

// 避免未使用时序接口警告：fmt 在错误包装与调试信息中使用。
var _ = fmt.Sprintf
