package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ngame/internal/config/model"
	"ngame/internal/config/repo"
)

// newRetentionTestService 构造带默认种子数据的 SQLite config 服务，供留存配置测试复用。
func newRetentionTestService(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "config.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := r.SeedDefault(context.Background()); err != nil {
		t.Fatalf("seed default: %v", err)
	}
	s := New(r, zap.NewNop())
	if err := s.Load(context.Background()); err != nil {
		t.Fatalf("load config: %v", err)
	}
	return s, db
}

// TestRetentionConfigLoaded 验证默认签到/任务/成就/引导配置可由 RPC 读取且种子幂等。
func TestRetentionConfigLoaded(t *testing.T) {
	s, _ := newRetentionTestService(t)
	ctx := context.Background()

	signin, err := s.GetSigninConfig(ctx, nil)
	if err != nil {
		t.Fatalf("get signin config: %v", err)
	}
	if !signin.GetEnabled() || signin.GetCycleDays() != 7 || signin.GetTimezone() != "Asia/Shanghai" {
		t.Fatalf("unexpected signin config: %+v", signin)
	}

	quests, err := s.ListQuests(ctx, nil)
	if err != nil || len(quests.GetQuests()) == 0 {
		t.Fatalf("list quests: len=%d err=%v", len(quests.GetQuests()), err)
	}
	achievements, err := s.ListAchievements(ctx, nil)
	if err != nil || len(achievements.GetAchievements()) == 0 {
		t.Fatalf("list achievements: len=%d err=%v", len(achievements.GetAchievements()), err)
	}
	guide, err := s.GetGuideConfig(ctx, nil)
	if err != nil || len(guide.GetSteps()) == 0 {
		t.Fatalf("get guide config: len=%d err=%v", len(guide.GetSteps()), err)
	}
}

// TestRetentionConfigRejectDuplicateID 验证任务与成就 ID 冲突时启动加载失败，
// 防止两者共享 player_quest_progress 时进度串线。
func TestRetentionConfigRejectDuplicateID(t *testing.T) {
	_, db := newRetentionTestService(t)
	ctx := context.Background()
	if err := db.WithContext(ctx).Create(&model.AchievementConfig{
		AchievementID: 101, Name: "conflict", Type: "battle_clear", Target: 1,
		RewardJSON: `{"gold":1}`, SortOrder: 99, Enabled: true, UpdatedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("insert conflicting achievement: %v", err)
	}
	s := New(repo.New(db), zap.NewNop())
	if err := s.Load(ctx); err == nil {
		t.Fatal("expected duplicate quest/achievement id to fail load")
	}
}
