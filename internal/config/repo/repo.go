// Package repo 提供 config 服务的数据访问。
package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/engine"
	"ngame/internal/config/model"
	"ngame/pkg/mysql"
)

// Repository 封装关卡配置与运营配置表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.StageConfig{}, &model.StageConfigVersion{},
		&model.StageMeta{}, &model.TowerLevelConfig{},
		&model.ShopProduct{}, &model.ItemConfig{},
		&model.SigninConfig{}, &model.QuestConfig{},
		&model.AchievementConfig{}, &model.GuideConfig{},
		&model.ConfigVersion{}, &model.ConfigRelease{},
	)
}

// DB 暴露只读/内部事务句柄，供 config 管理端口回填版本与查询当前版本使用。
func (r *Repository) DB() *gorm.DB { return r.db }

// stageTemplate 返回本地默认关卡配置模板。
//
// 阶段一需要至少 3 个关卡才能演示“第一关解锁、第二关需前置星级”的完整目录；
// 后两关在默认关卡基础上调整 ID 与基础属性，仅用于本地冒烟与验收。
func stageTemplate(stageID int32) engine.Config {
	cfg := engine.DefaultStage()
	cfg.StageID = stageID
	cfg.Version = 1
	switch stageID {
	case 1:
		return cfg
	case 2:
		cfg.BaseHP = 1100
		cfg.StartGold = 500
		cfg.Waves = []engine.WaveConfig{
			{StartTick: 0, EnemyID: 1, Count: 6, IntervalTicks: 10},
			{StartTick: 100, EnemyID: 1, Count: 6, IntervalTicks: 10},
			{StartTick: 200, EnemyID: 1, Count: 6, IntervalTicks: 10},
		}
		return cfg
	case 4:
		return phase2StageTemplate(cfg)
	default:
		cfg.BaseHP = 1200
		cfg.StartGold = 500
		cfg.Waves = []engine.WaveConfig{
			{StartTick: 0, EnemyID: 1, Count: 7, IntervalTicks: 10},
			{StartTick: 100, EnemyID: 1, Count: 7, IntervalTicks: 10},
			{StartTick: 200, EnemyID: 1, Count: 7, IntervalTicks: 10},
		}
		return cfg
	}
}

// phase2StageTemplate 构造阶段二新机制演示关卡（多攻击模式/元素伤害/飞行/分裂/Boss/主动技能/
// 波次奖励与提前召唤），用于本地冒烟验证引擎扩展可通关且重放一致。
func phase2StageTemplate(cfg engine.Config) engine.Config {
	cfg.EngineVersion = engine.EngineVersionMechanics
	cfg.Mode = engine.ModeChallenge
	cfg.BaseHP = 1000
	cfg.StartGold = 500
	cfg.Towers = []engine.TowerConfig{
		{
			ID: 1, Cost: 100, Range: 420 * engine.Scale, Damage: 70, IntervalTicks: 10,
			UpgradeCost: 50, MaxLevel: 3,
			DamageType: engine.DamageTypePhysical, AttackMode: engine.AttackModeAOE,
			SplashRadius: 140 * engine.Scale, MaxTargets: 5,
		},
		{
			ID: 2, Cost: 120, Range: 460 * engine.Scale, Damage: 55, IntervalTicks: 12,
			UpgradeCost: 60, MaxLevel: 3,
			DamageType: engine.DamageTypeMagic, AttackMode: engine.AttackModeChain,
			SplashRadius: 220 * engine.Scale, ChainCount: 3, MaxTargets: 3,
			SlowPercent: 25, SlowTicks: 15,
			CritChanceBP: 2000, CritMultiplierBP: 18000,
			CanTargetAir: true,
		},
	}
	cfg.Enemies = []engine.EnemyConfig{
		{ID: 1, HP: 120, Speed: 20 * engine.Scale, Reward: 12, Damage: 8, Armor: 1000},
		{ID: 2, HP: 70, Speed: 26 * engine.Scale, Reward: 15, Damage: 8, Flying: true, MagicResist: 1500},
		{
			ID: 3, HP: 420, Speed: 12 * engine.Scale, Reward: 50, Damage: 20,
			Armor: 2500, Shield: 80, Boss: true,
			SplitEnemyID: 4, SplitCount: 2, EnragePercent: 30,
		},
		{ID: 4, HP: 60, Speed: 24 * engine.Scale, Reward: 8, Damage: 4},
	}
	cfg.Waves = []engine.WaveConfig{
		{StartTick: 0, EnemyID: 1, Count: 4, IntervalTicks: 14, Name: "armored", RewardGold: 40},
		{StartTick: 70, EnemyID: 2, Count: 3, IntervalTicks: 18, Name: "flying", RewardGold: 50, EarlyCallReward: 80},
		{StartTick: 150, EnemyID: 3, Count: 1, IntervalTicks: 10, Name: "boss", IsBoss: true, RewardGold: 120},
	}
	cfg.Skills = []engine.SkillConfig{
		{
			ID: 1, Name: "meteor", GoldCost: 30, CooldownTicks: 50,
			Damage: 120, Radius: 220 * engine.Scale, FreezeTicks: 15,
			TargetMode: engine.SkillTargetPoint,
		},
		{
			ID: 2, Name: "repair", BaseHeal: 150, CooldownTicks: 120,
			TargetMode: engine.SkillTargetSelf,
		},
	}
	return cfg
}

// SeedDefault 在表为空时写入引擎内置示例关卡、关卡目录与养成/商店/道具配置，
// 便于本地骨架冒烟；同时把当前所有配置回填到版本快照表，兼容升级前已存在的数据库。
func (r *Repository) SeedDefault(ctx context.Context) error {
	now := time.Now()
	// 1. 关卡配置：逐个模板补齐缺失 stage_id，已有配置不覆盖，避免冲掉运营修改
	for _, id := range []int32{1, 2, 3, 4} {
		var count int64
		if err := r.db.WithContext(ctx).Model(&model.StageConfig{}).
			Where("stage_id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		cfg := stageTemplate(id)
		b, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		row := &model.StageConfig{
			StageID:    cfg.StageID,
			Version:    int32(cfg.Version),
			ConfigJSON: string(b),
			UpdatedAt:  now,
		}
		if err := r.db.WithContext(ctx).Create(row).Error; err != nil {
			return err
		}
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.StageConfigVersion{
				StageID:    row.StageID,
				Version:    row.Version,
				ConfigJSON: row.ConfigJSON,
				UpdatedAt:  now,
			}).Error; err != nil {
			return err
		}
	}

	// 回填历史缺失的版本快照
	var rows []model.StageConfig
	if err := r.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		ver := &model.StageConfigVersion{
			StageID:    row.StageID,
			Version:    row.Version,
			ConfigJSON: row.ConfigJSON,
			UpdatedAt:  row.UpdatedAt,
		}
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(ver).Error; err != nil {
			return err
		}
	}

	// 2. 关卡目录与奖励配置
	metas := []model.StageMeta{
		{
			StageID: 1, Name: "初入防线", ChapterID: 1, ChapterName: "第一章 新手村",
			ChapterOrder: 1, StageOrder: 1, UnlockPrevStageID: 0, UnlockPrevStars: 0,
			FirstClearRewardJSON: `{"gold":200,"diamond":10,"exp":50,"items":[{"item_id":1,"count":1}]}`,
			StarRewardsJSON:      `{"stars_3":{"gold":100,"diamond":5,"items":[{"item_id":1,"count":1}]}}`,
			Enabled:              true, UpdatedAt: now,
		},
		{
			StageID: 2, Name: "幽暗小径", ChapterID: 1, ChapterName: "第一章 新手村",
			ChapterOrder: 1, StageOrder: 2, UnlockPrevStageID: 1, UnlockPrevStars: 1,
			FirstClearRewardJSON: `{"gold":300,"diamond":15,"exp":80,"items":[{"item_id":1,"count":2}]}`,
			StarRewardsJSON:      `{"stars_3":{"gold":150,"diamond":5}}`,
			Enabled:              true, UpdatedAt: now,
		},
		{
			StageID: 3, Name: "熔岩隘口", ChapterID: 2, ChapterName: "第二章 熔岩边境",
			ChapterOrder: 2, StageOrder: 1, UnlockPrevStageID: 2, UnlockPrevStars: 2,
			FirstClearRewardJSON: `{"gold":400,"diamond":20,"exp":100,"items":[{"item_id":2,"count":1}]}`,
			StarRewardsJSON:      `{"stars_3":{"gold":200,"diamond":10}}`,
			Enabled:              true, UpdatedAt: now,
		},
		{
			// 机制试炼关不设前置，便于任意新玩家直接体验阶段二机制（本地冒烟使用）。
			StageID: 4, Name: "机制试炼", ChapterID: 2, ChapterName: "第二章 熔岩边境",
			ChapterOrder: 2, StageOrder: 2, UnlockPrevStageID: 0, UnlockPrevStars: 0,
			FirstClearRewardJSON: `{"gold":500,"diamond":20,"exp":100}`,
			StarRewardsJSON:      `{"stars_3":{"gold":100,"diamond":5}}`,
			Enabled:              true, UpdatedAt: now,
		},
	}
	for i := range metas {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&metas[i]).Error; err != nil {
			return err
		}
	}

	// 3. 防御塔局外升级配置
	towerCfg := model.TowerLevelConfig{
		TowerID: 1, MaxLevel: 5,
		UnlockCost: 0, UnlockCurrency: "gold",
		UpgradeCostBase: 100, UpgradeCostStep: 50, UpgradeCurrency: "gold",
		DamageGrowthBP: 2000, RangeGrowthBP: 500, IntervalReductionTicks: 1,
		UpdatedAt: now,
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&towerCfg).Error; err != nil {
		return err
	}

	// 4. 虚拟商店商品
	products := []model.ShopProduct{
		{
			ProductID: "gold_item_box", Name: "金币道具箱", Description: "消耗金币购买道具与经验",
			Currency: "gold", Price: 100,
			RewardJSON: `{"gold":0,"exp":20,"items":[{"item_id":1,"count":2}]}`,
			LimitType:  "daily", LimitCount: 3, SortOrder: 1, Enabled: true, UpdatedAt: now,
		},
		{
			ProductID: "diamond_item_box", Name: "钻石道具箱", Description: "消耗钻石购买高级道具",
			Currency: "diamond", Price: 5,
			RewardJSON: `{"exp":50,"items":[{"item_id":2,"count":1}]}`,
			LimitType:  "weekly", LimitCount: 2, SortOrder: 2, Enabled: true, UpdatedAt: now,
		},
		{
			ProductID: "material_pack", Name: "强化材料包", Description: "不限购的基础材料包",
			Currency: "gold", Price: 50,
			RewardJSON: `{"items":[{"item_id":1,"count":1}]}`,
			LimitType:  "none", LimitCount: 0, SortOrder: 3, Enabled: true, UpdatedAt: now,
		},
	}
	for i := range products {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&products[i]).Error; err != nil {
			return err
		}
	}

	// 5. 道具使用效果配置
	items := []model.ItemConfig{
		{
			ItemID: 1, Name: "金币袋", Description: "使用后获得 100 金币",
			EffectJSON: `{"gold":100}`, Enabled: true, UpdatedAt: now,
		},
		{
			ItemID: 2, Name: "资源宝箱", Description: "使用后获得金币、钻石与道具",
			EffectJSON: `{"gold":50,"diamond":2,"items":[{"item_id":1,"count":1}]}`, Enabled: true, UpdatedAt: now,
		},
	}
	for i := range items {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&items[i]).Error; err != nil {
			return err
		}
	}
	// 6. 阶段二留存配置：签到 / 任务 / 成就 / 新手引导
	if err := r.seedRetention(ctx, now); err != nil {
		return err
	}
	// 7. 阶段三批次 C：默认客户端版本配置（feature_flag 默认无开关即全部关闭）
	if err := r.seedGovernance(ctx, now); err != nil {
		return err
	}
	return nil
}

// ListAll 返回全部关卡配置的最新版本。
func (r *Repository) ListAll(ctx context.Context) ([]model.StageConfig, error) {
	var rows []model.StageConfig
	if err := mysql.Primary(r.db.WithContext(ctx)).Order("stage_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListVersions 返回全部关卡配置的历史版本快照。
func (r *Repository) ListVersions(ctx context.Context) ([]model.StageConfigVersion, error) {
	var rows []model.StageConfigVersion
	if err := mysql.Primary(r.db.WithContext(ctx)).Order("stage_id ASC, version ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListStageMetas 返回按章节与关卡顺序排列的关卡目录。
func (r *Repository) ListStageMetas(ctx context.Context) ([]model.StageMeta, error) {
	var rows []model.StageMeta
	if err := mysql.Primary(r.db.WithContext(ctx)).
		Order("chapter_order ASC, stage_order ASC, stage_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListTowerLevels 返回全部防御塔升级配置。
func (r *Repository) ListTowerLevels(ctx context.Context) ([]model.TowerLevelConfig, error) {
	var rows []model.TowerLevelConfig
	if err := mysql.Primary(r.db.WithContext(ctx)).Order("tower_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListShopProducts 返回全部虚拟商品配置（按排序字段）。
func (r *Repository) ListShopProducts(ctx context.Context) ([]model.ShopProduct, error) {
	var rows []model.ShopProduct
	if err := mysql.Primary(r.db.WithContext(ctx)).Order("sort_order ASC, product_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListItemConfigs 返回全部道具效果配置。
func (r *Repository) ListItemConfigs(ctx context.Context) ([]model.ItemConfig, error) {
	var rows []model.ItemConfig
	if err := mysql.Primary(r.db.WithContext(ctx)).Order("item_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
