package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/model"
)

// TestAssistConfigPublishLoadRollback 验证助战配置默认关闭、发布校验、内存刷新、管理端查询与回滚。
func TestAssistConfigPublishLoadRollback(t *testing.T) {
	s, _ := newAdminTestService(t)
	ctx := context.Background()

	// 未发布时默认关闭，管理端无当前配置
	def, err := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{})
	if err != nil || def.GetEnabled() || def.GetMaxTowerLevel() != 0 || len(def.GetAllowedStageIds()) != 0 {
		t.Fatalf("default assist config unexpected: %+v err=%v", def, err)
	}
	if _, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "assist_config", ConfigKey: "default"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unpublished assist config get want NotFound, got %v", err)
	}

	// 非法配置校验
	badCases := []struct {
		name, key, body string
	}{
		{"bad key", "other", `{"enabled":true,"max_tower_level":10}`},
		{"bad json", "default", `{`},
		{"max tower high", "default", `{"enabled":true,"max_tower_level":1001}`},
		{"daily limit high", "default", `{"enabled":true,"max_tower_level":10,"daily_limit":1001}`},
		{"bad stage id", "default", `{"enabled":true,"max_tower_level":10,"allowed_stage_ids":[0]}`},
		{"bad tower id", "default", `{"enabled":true,"max_tower_level":10,"allowed_tower_ids":[-1]}`},
		{"enabled without max level", "default", `{"enabled":true}`},
	}
	for _, tc := range badCases {
		_, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
			ConfigType: "assist_config", ConfigKey: tc.key, ConfigJson: tc.body,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: code=%v want InvalidArgument (err=%v)", tc.name, status.Code(err), err)
		}
	}

	valid := `{"enabled":true,"allowed_stage_ids":[1,4],"allowed_tower_ids":[1,2],"max_tower_level":100,"daily_limit":803}`
	entry, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "assist_config", ConfigKey: "default", ConfigJson: valid, ExpectedVersion: 0,
		Operator: "ops", Reason: "open assist",
	})
	if err != nil || entry.GetVersion() != 1 || entry.GetConfigType() != model.ConfigTypeAssist {
		t.Fatalf("publish assist_config unexpected: entry=%+v err=%v", entry, err)
	}
	info, err := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{})
	if err != nil || !info.GetEnabled() || info.GetMaxTowerLevel() != 100 || info.GetDailyLimit() != 803 ||
		len(info.GetAllowedStageIds()) != 2 || info.GetAllowedStageIds()[1] != 4 ||
		len(info.GetAllowedTowerIds()) != 2 || info.GetAllowedTowerIds()[1] != 2 {
		t.Fatalf("loaded assist config unexpected: %+v err=%v", info, err)
	}
	// 返回副本：调用方修改切片不影响缓存
	info.AllowedStageIds[0] = 999
	again, _ := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{})
	if again.GetAllowedStageIds()[0] != 1 {
		t.Fatalf("assist config cache mutated through reply: %+v", again)
	}

	// 管理端当前配置列表/单查询能识别 assist_config（防止误报未配置与版本冲突）
	filtered, err := s.ListConfigs(ctx, &configv1.AdminListConfigsRequest{ConfigType: "assist_config"})
	if err != nil || len(filtered.GetEntries()) != 1 || filtered.GetEntries()[0].GetConfigKey() != "default" || filtered.GetEntries()[0].GetVersion() != 1 {
		t.Fatalf("list assist configs unexpected: %+v err=%v", filtered, err)
	}
	cur, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "assist_config", ConfigKey: "default"})
	if err != nil || cur.GetVersion() != 1 {
		t.Fatalf("get assist config unexpected: %+v err=%v", cur, err)
	}

	// 乐观锁冲突与关闭版本
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "assist_config", ConfigKey: "default", ConfigJson: valid, ExpectedVersion: 0,
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("version conflict want Aborted, got %v", err)
	}
	off := `{"enabled":false}`
	if e2, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "assist_config", ConfigKey: "default", ConfigJson: off, ExpectedVersion: 1,
	}); err != nil || e2.GetVersion() != 2 {
		t.Fatalf("publish v2 unexpected: %+v err=%v", e2, err)
	}
	if info, _ := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{}); info.GetEnabled() {
		t.Fatalf("assist config should be disabled after v2: %+v", info)
	}
	// 回滚复制为新版本 v3
	rb, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "assist_config", ConfigKey: "default", TargetVersion: 1, ExpectedVersion: 2,
	})
	if err != nil || rb.GetVersion() != 3 {
		t.Fatalf("rollback assist config unexpected: %+v err=%v", rb, err)
	}
	if info, _ := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{}); !info.GetEnabled() || info.GetDailyLimit() != 803 {
		t.Fatalf("assist config after rollback unexpected: %+v", info)
	}

	// 更高版本损坏时 Load 失败并保留旧缓存，避免错误配置流入战斗开局
	bad := model.ConfigVersion{
		ConfigType: model.ConfigTypeAssist, ConfigKey: "default", Version: 99, ContentJSON: `{broken`,
	}
	if err := s.repo.DB().Create(&bad).Error; err != nil {
		t.Fatalf("insert corrupt assist version: %v", err)
	}
	if err := s.Load(ctx); err == nil {
		t.Fatal("Load should fail on corrupt assist_config payload")
	}
	if info, _ := s.GetAssistConfig(ctx, &configv1.GetAssistConfigRequest{}); !info.GetEnabled() || info.GetDailyLimit() != 803 {
		t.Fatalf("old assist config cache should remain after failed Load: %+v", info)
	}
	// 数值越界同样拒绝加载
	bad.ContentJSON = `{"enabled":true,"max_tower_level":1001}`
	bad.Version = 100
	if err := s.repo.DB().Create(&bad).Error; err != nil {
		t.Fatalf("insert out-of-range assist version: %v", err)
	}
	if err := s.Load(ctx); err == nil {
		t.Fatal("Load should fail on out-of-range assist_config numbers")
	}
}
