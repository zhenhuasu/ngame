// Package repo 提供留存类配置的查询与默认种子写入。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/config/model"
	"ngame/pkg/mysql"
)

// seedRetention 写入阶段二留存默认配置；已存在的行不覆盖，避免覆盖运营调整。
func (r *Repository) seedRetention(ctx context.Context, now time.Time) error {
	signin := model.SigninConfig{
		ID:        1,
		CycleDays: 7,
		DailyRewardsJSON: `{` +
			`"1":{"gold":100},` +
			`"2":{"gold":120},` +
			`"3":{"gold":140,"exp":20},` +
			`"4":{"gold":160},` +
			`"5":{"gold":180,"exp":30},` +
			`"6":{"gold":200},` +
			`"7":{"gold":300,"diamond":10}` +
			`}`,
		StreakRewardsJSON: `{"3":{"gold":200},"7":{"diamond":20}}`,
		Timezone:          "Asia/Shanghai",
		Enabled:           true,
		UpdatedAt:         now,
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&signin).Error; err != nil {
		return err
	}

	quests := []model.QuestConfig{
		{
			QuestID: 101, Name: "每日登录", Description: "登录游戏即可领取奖励",
			Type: "login", Target: 1, Period: "daily",
			RewardJSON: `{"gold":100,"exp":20}`, Jump: "signin", SortOrder: 1, Enabled: true, UpdatedAt: now,
		},
		{
			QuestID: 102, Name: "每日通关", Description: "完成任意关卡 1 次",
			Type: "battle_clear", Target: 1, Period: "daily",
			RewardJSON: `{"gold":150,"exp":30}`, Jump: "stages", SortOrder: 2, Enabled: true, UpdatedAt: now,
		},
		{
			QuestID: 103, Name: "每周奋战", Description: "本周通关任意关卡 3 次",
			Type: "battle_clear", Target: 3, Period: "weekly",
			RewardJSON: `{"gold":500,"diamond":5}`, Jump: "stages", SortOrder: 3, Enabled: true, UpdatedAt: now,
		},
		{
			QuestID: 104, Name: "清剿敌人", Description: "每日击杀 10 个敌人",
			Type: "battle_kill", Target: 10, Period: "daily",
			RewardJSON: `{"gold":120}`, Jump: "stages", SortOrder: 4, Enabled: true, UpdatedAt: now,
		},
		{
			QuestID: 105, Name: "商城消费", Description: "本周在商城购买 1 次商品",
			Type: "shop_purchase", Target: 1, Period: "weekly",
			RewardJSON: `{"gold":80}`, Jump: "shop", SortOrder: 5, Enabled: true, UpdatedAt: now,
		},
		{
			QuestID: 106, Name: "每日充值", Description: "今日完成 1 笔充值",
			Type: "recharge", Target: 1, Period: "daily",
			RewardJSON: `{"diamond":10}`, Jump: "shop", SortOrder: 6, Enabled: true, UpdatedAt: now,
		},
	}
	for i := range quests {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&quests[i]).Error; err != nil {
			return err
		}
	}

	achievements := []model.AchievementConfig{
		{
			AchievementID: 1001, Name: "初战告捷", Description: "累计通关 1 次",
			Type: "battle_clear", Target: 1,
			RewardJSON: `{"gold":200}`, Jump: "stages", SortOrder: 1, Enabled: true, UpdatedAt: now,
		},
		{
			AchievementID: 1002, Name: "百战不殆", Description: "累计通关 10 次",
			Type: "battle_clear", Target: 10,
			RewardJSON: `{"gold":1000,"diamond":20}`, Jump: "stages", SortOrder: 2, Enabled: true, UpdatedAt: now,
		},
		{
			AchievementID: 1003, Name: "千军破", Description: "累计击杀 20 个敌人",
			Type: "battle_kill", Target: 20,
			RewardJSON: `{"gold":300}`, Jump: "stages", SortOrder: 3, Enabled: true, UpdatedAt: now,
		},
		{
			AchievementID: 1004, Name: "商城达人", Description: "累计购买 3 次商品",
			Type: "shop_purchase", Target: 3,
			RewardJSON: `{"gold":300}`, Jump: "shop", SortOrder: 4, Enabled: true, UpdatedAt: now,
		},
		{
			AchievementID: 1005, Name: "首充礼赞", Description: "累计充值 1 次",
			Type: "recharge", Target: 1,
			RewardJSON: `{"diamond":30}`, Jump: "shop", SortOrder: 5, Enabled: true, UpdatedAt: now,
		},
		{
			AchievementID: 1006, Name: "消费先锋", Description: "累计在商城消费 100 金币",
			Type: "spend_gold", Target: 100,
			RewardJSON: `{"gold":100}`, Jump: "shop", SortOrder: 6, Enabled: true, UpdatedAt: now,
		},
	}
	for i := range achievements {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&achievements[i]).Error; err != nil {
			return err
		}
	}

	guideSteps := []model.GuideConfig{
		{Step: 1, Title: "选择关卡", Description: "进入关卡列表并选择第一关", RewardJSON: `{}`, Enabled: true, UpdatedAt: now},
		{Step: 2, Title: "建造防御塔", Description: "在可建造槽位布置防御塔", RewardJSON: `{"gold":50}`, Enabled: true, UpdatedAt: now},
		{Step: 3, Title: "完成首战", Description: "完成一场战斗并领取奖励", RewardJSON: `{"gold":100}`, Enabled: true, UpdatedAt: now},
	}
	for i := range guideSteps {
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&guideSteps[i]).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetSigninConfig 返回签到配置。未配置返回 (nil, nil)。
func (r *Repository) GetSigninConfig(ctx context.Context) (*model.SigninConfig, error) {
	var row model.SigninConfig
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", 1).First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// ListQuests 返回按排序字段排列的任务配置。
func (r *Repository) ListQuests(ctx context.Context) ([]model.QuestConfig, error) {
	var rows []model.QuestConfig
	err := mysql.Primary(r.db.WithContext(ctx)).Order("sort_order ASC, quest_id ASC").Find(&rows).Error
	return rows, err
}

// ListAchievements 返回按排序字段排列的成就配置。
func (r *Repository) ListAchievements(ctx context.Context) ([]model.AchievementConfig, error) {
	var rows []model.AchievementConfig
	err := mysql.Primary(r.db.WithContext(ctx)).Order("sort_order ASC, achievement_id ASC").Find(&rows).Error
	return rows, err
}

// ListGuideConfigs 返回按步骤升序排列的新手引导配置。
func (r *Repository) ListGuideConfigs(ctx context.Context) ([]model.GuideConfig, error) {
	var rows []model.GuideConfig
	err := mysql.Primary(r.db.WithContext(ctx)).Order("step ASC").Find(&rows).Error
	return rows, err
}
