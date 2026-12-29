package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/model"
)

// TestClientVersionPublishLoadRollback 验证 client_version 种子默认、发布校验、内存刷新、版本查询与回滚。
func TestClientVersionPublishLoadRollback(t *testing.T) {
	s, _ := newAdminTestService(t)
	ctx := context.Background()

	// 种子默认 all 平台 1.0.0 不强更；未单独配置的平台回退 all。
	def, err := s.GetClientVersion(ctx, &configv1.GetClientVersionRequest{Platform: "android"})
	if err != nil || def.GetPlatform() != "all" || def.GetLatestVersion() != "1.0.0" || def.GetMinVersion() != "1.0.0" || def.GetForceUpdate() {
		t.Fatalf("seed client version unexpected: reply=%+v err=%v", def, err)
	}

	// 发布 android 版本：版本号带 v 前缀会被规范化。
	content := `{"platform":"android","min_version":"v1.2.0","latest_version":"1.5.0","force_update":true,"download_url":"https://example.com/a.apk","announcement":"请升级"}`
	entry, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "client_version", ConfigKey: "android", ConfigJson: content, ExpectedVersion: 0,
		Operator: "ops", Reason: "force update",
	})
	if err != nil || entry.GetVersion() != 1 || entry.GetConfigType() != model.ConfigTypeClientVer {
		t.Fatalf("publish client_version unexpected: entry=%+v err=%v", entry, err)
	}
	info, err := s.GetClientVersion(ctx, &configv1.GetClientVersionRequest{Platform: "android"})
	if err != nil || info.GetPlatform() != "android" || info.GetMinVersion() != "1.2.0" ||
		info.GetLatestVersion() != "1.5.0" || !info.GetForceUpdate() || info.GetDownloadUrl() == "" {
		t.Fatalf("loaded client version unexpected: %+v err=%v", info, err)
	}
	if ios, err := s.GetClientVersion(ctx, &configv1.GetClientVersionRequest{Platform: "ios"}); err != nil || ios.GetPlatform() != "all" {
		t.Fatalf("ios should fallback all: %+v err=%v", ios, err)
	}
	var payload model.ClientVersionPayload
	if err := json.Unmarshal([]byte(entry.GetConfigJson()), &payload); err != nil || payload.MinVersion != "1.2.0" {
		t.Fatalf("normalized payload unexpected: %+v err=%v", payload, err)
	}

	// 乐观锁冲突。
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "client_version", ConfigKey: "android", ConfigJson: content, ExpectedVersion: 0,
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("version conflict code=%v want Aborted", status.Code(err))
	}

	// 管理端当前配置与历史版本可查。
	cur, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "client_version", ConfigKey: "android"})
	if err != nil || cur.GetVersion() != 1 {
		t.Fatalf("get config unexpected: %+v err=%v", cur, err)
	}
	versions, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{ConfigType: "client_version", ConfigKey: "android"})
	if err != nil || len(versions.GetEntries()) != 1 || versions.GetEntries()[0].GetVersion() != 1 {
		t.Fatalf("list versions unexpected: %+v err=%v", versions, err)
	}

	// 发布 v2 后回滚到 v1，回滚复制为新版本 v3。
	v2 := `{"platform":"android","min_version":"1.3.0","latest_version":"2.0.0","force_update":false}`
	if e2, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "client_version", ConfigKey: "android", ConfigJson: v2, ExpectedVersion: 1,
	}); err != nil || e2.GetVersion() != 2 {
		t.Fatalf("publish v2 unexpected: %+v err=%v", e2, err)
	}
	rb, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "client_version", ConfigKey: "android", TargetVersion: 1, ExpectedVersion: 2,
		Operator: "ops", Reason: "rollback",
	})
	if err != nil || rb.GetVersion() != 3 {
		t.Fatalf("rollback unexpected: %+v err=%v", rb, err)
	}
	after, err := s.GetClientVersion(ctx, &configv1.GetClientVersionRequest{Platform: "android"})
	if err != nil || after.GetMinVersion() != "1.2.0" || after.GetLatestVersion() != "1.5.0" || !after.GetForceUpdate() {
		t.Fatalf("after rollback unexpected: %+v err=%v", after, err)
	}
}

// TestClientVersionPublishValidation 验证 client_version 非法平台、版本号与强更约束均被拒绝。
func TestClientVersionPublishValidation(t *testing.T) {
	s, _ := newAdminTestService(t)
	ctx := context.Background()
	cases := []struct {
		name, key, body string
	}{
		{"bad key", "window", `{"min_version":"1.0.0","latest_version":"1.0.0"}`},
		{"platform mismatch", "android", `{"platform":"ios","min_version":"1.0.0","latest_version":"1.0.0"}`},
		{"missing versions", "all", `{"platform":"all"}`},
		{"invalid min", "all", `{"min_version":"1.x","latest_version":"1.0.0"}`},
		{"invalid latest", "all", `{"min_version":"1.0.0","latest_version":"1.0.0.0"}`},
		{"latest below min", "all", `{"min_version":"2.0.0","latest_version":"1.0.0"}`},
		{"force without latest", "all", `{"min_version":"1.0.0","force_update":true}`},
		{"bad json", "all", `{`},
	}
	for _, tc := range cases {
		_, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
			ConfigType: "client_version", ConfigKey: tc.key, ConfigJson: tc.body,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: code=%v want InvalidArgument (err=%v)", tc.name, status.Code(err), err)
		}
	}
}

// TestFeatureFlagPublishLoadRollback 验证功能开关发布、加载、类型过滤、历史版本与回滚。
func TestFeatureFlagPublishLoadRollback(t *testing.T) {
	s, _ := newAdminTestService(t)
	ctx := context.Background()

	content := `{"enabled":true,"regions":[" cn ","us"],"whitelist_player_ids":[1001,1002],"percentage":20,"description":"新玩法灰度"}`
	entry, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "feature_flag", ConfigKey: "new_gameplay", ConfigJson: content, ExpectedVersion: 0,
		Operator: "ops", Reason: "canary",
	})
	if err != nil || entry.GetVersion() != 1 || entry.GetConfigType() != model.ConfigTypeFeatureFlag {
		t.Fatalf("publish feature_flag unexpected: entry=%+v err=%v", entry, err)
	}
	flags, err := s.ListFeatureFlags(ctx, &configv1.ListFeatureFlagsRequest{})
	if err != nil || len(flags.GetFlags()) != 1 {
		t.Fatalf("list feature flags unexpected: %+v err=%v", flags, err)
	}
	f := flags.GetFlags()[0]
	if f.GetName() != "new_gameplay" || !f.GetEnabled() || len(f.GetRegions()) != 2 ||
		f.GetRegions()[0] != "cn" || len(f.GetWhitelistPlayerIds()) != 2 || f.GetPercentage() != 20 ||
		f.GetDescription() != "新玩法灰度" {
		t.Fatalf("feature flag payload unexpected: %+v", f)
	}

	// 新版关闭开关，再回滚到启用版本。
	off := `{"enabled":false,"percentage":0}`
	if e2, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "feature_flag", ConfigKey: "new_gameplay", ConfigJson: off, ExpectedVersion: 1,
	}); err != nil || e2.GetVersion() != 2 {
		t.Fatalf("publish v2 unexpected: %+v err=%v", e2, err)
	}
	if flags, _ := s.ListFeatureFlags(ctx, &configv1.ListFeatureFlagsRequest{}); len(flags.GetFlags()) != 1 || flags.GetFlags()[0].GetEnabled() {
		t.Fatalf("flag should be disabled after v2: %+v", flags)
	}
	rb, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "feature_flag", ConfigKey: "new_gameplay", TargetVersion: 1, ExpectedVersion: 2,
	})
	if err != nil || rb.GetVersion() != 3 {
		t.Fatalf("rollback feature flag unexpected: %+v err=%v", rb, err)
	}
	if flags, _ := s.ListFeatureFlags(ctx, &configv1.ListFeatureFlagsRequest{}); len(flags.GetFlags()) != 1 || !flags.GetFlags()[0].GetEnabled() {
		t.Fatalf("flag should be re-enabled after rollback: %+v", flags)
	}

	// 按 config_type 过滤当前配置仅返回 feature_flag。
	filtered, err := s.ListConfigs(ctx, &configv1.AdminListConfigsRequest{ConfigType: "feature_flag"})
	if err != nil || len(filtered.GetEntries()) != 1 || filtered.GetEntries()[0].GetConfigKey() != "new_gameplay" {
		t.Fatalf("filtered configs unexpected: %+v err=%v", filtered, err)
	}
}

// TestFeatureFlagPublishValidation 验证功能开关百分比、白名单、Region、描述与 key 校验。
func TestFeatureFlagPublishValidation(t *testing.T) {
	s, _ := newAdminTestService(t)
	ctx := context.Background()
	cases := []struct {
		name, key, body string
	}{
		{"bad key", "bad key!", `{"enabled":true}`},
		{"percentage high", "ok", `{"enabled":true,"percentage":101}`},
		{"percentage low", "ok", `{"enabled":true,"percentage":-1}`},
		{"bad whitelist", "ok", `{"enabled":true,"whitelist_player_ids":[0]}`},
		{"empty region", "ok", `{"enabled":true,"regions":[" "]}`},
		{"long description", "ok", `{"enabled":true,"description":"` + strings.Repeat("a", 513) + `"}`},
		{"bad json", "ok", `not-json`},
	}
	for _, tc := range cases {
		_, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
			ConfigType: "feature_flag", ConfigKey: tc.key, ConfigJson: tc.body,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: code=%v want InvalidArgument (err=%v)", tc.name, status.Code(err), err)
		}
	}
}

// TestLoadGovernanceKeepsOldCacheOnFailure 验证 Load 遇到损坏治理配置时返回错误并保留旧内存缓存。
func TestLoadGovernanceKeepsOldCacheOnFailure(t *testing.T) {
	s, db := newAdminTestService(t)
	ctx := context.Background()
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "feature_flag", ConfigKey: "stable", ConfigJson: `{"enabled":true,"percentage":100}`,
	}); err != nil {
		t.Fatalf("publish flag: %v", err)
	}
	// 插入损坏的更高版本，模拟脏数据/异常发布；Load 必须失败且不清空旧缓存。
	bad := model.ConfigVersion{
		ConfigType: model.ConfigTypeFeatureFlag, ConfigKey: "stable", Version: 99, ContentJSON: `{broken`,
	}
	if err := db.Create(&bad).Error; err != nil {
		t.Fatalf("insert corrupt version: %v", err)
	}
	if err := s.Load(ctx); err == nil {
		t.Fatal("Load should fail on corrupt feature_flag payload")
	}
	flags, err := s.ListFeatureFlags(ctx, &configv1.ListFeatureFlagsRequest{})
	if err != nil || len(flags.GetFlags()) != 1 || !flags.GetFlags()[0].GetEnabled() {
		t.Fatalf("old cache should remain after failed Load: %+v err=%v", flags, err)
	}
}
