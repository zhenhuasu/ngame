package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/engine"
	"ngame/internal/config/model"
	"ngame/internal/config/repo"
)

// newAdminTestService 构造带默认种子数据的 SQLite config 服务，供管理端发布/回滚测试复用。
func newAdminTestService(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "config_admin.db")), &gorm.Config{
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

// TestEnsureVersionBaselineIdempotent 验证存量配置回填 v1 版本快照且重复调用不覆盖已有版本。
func TestEnsureVersionBaselineIdempotent(t *testing.T) {
	s, db := newAdminTestService(t)
	ctx := context.Background()

	// 种子只回填了关卡版本，非关卡配置在基线前查不到历史版本
	before, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
	})
	if err != nil || len(before.GetEntries()) != 0 {
		t.Fatalf("versions before baseline = %d err=%v", len(before.GetEntries()), err)
	}
	if err := s.EnsureVersionBaseline(ctx); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	after, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
	})
	if err != nil || len(after.GetEntries()) != 1 || after.GetEntries()[0].GetVersion() != 1 {
		t.Fatalf("versions after baseline = %+v err=%v", after.GetEntries(), err)
	}
	// 重复调用幂等：仍只有 v1
	if err := s.EnsureVersionBaseline(ctx); err != nil {
		t.Fatalf("second baseline: %v", err)
	}
	var cnt int64
	if err := db.Model(&model.ConfigVersion{}).
		Where("config_type = ? AND config_key = ? AND version = ?", model.ConfigTypeShop, "gold_item_box", 1).
		Count(&cnt).Error; err != nil || cnt != 1 {
		t.Fatalf("baseline rows = %d err=%v", cnt, err)
	}
	// 已有更高版本时不覆盖：先发布 v2，再跑基线不能改回 v1
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "1", ConfigJson: `{"item_id":1,"name":"新版金币袋","description":"desc","effect_json":"{\"gold\":200}","enabled":true}`,
		ExpectedVersion: 1, Operator: "alice",
	}); err != nil {
		t.Fatalf("publish item: %v", err)
	}
	if err := s.EnsureVersionBaseline(ctx); err != nil {
		t.Fatalf("baseline after publish: %v", err)
	}
	itemVersions, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{ConfigType: "item", ConfigKey: "1"})
	if err != nil || len(itemVersions.GetEntries()) != 2 || itemVersions.GetEntries()[0].GetVersion() != 2 {
		t.Fatalf("item versions = %+v err=%v", itemVersions.GetEntries(), err)
	}
}

// TestPublishAndRollbackGenericConfig 验证非关卡配置发布、乐观锁、回滚复制旧版本为新版本与流水记录。
func TestPublishAndRollbackGenericConfig(t *testing.T) {
	s, db := newAdminTestService(t)
	ctx := context.Background()
	if err := s.EnsureVersionBaseline(ctx); err != nil {
		t.Fatalf("baseline: %v", err)
	}

	current, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "shop_product", ConfigKey: "gold_item_box"})
	if err != nil || current.GetVersion() != 1 {
		t.Fatalf("initial config = %+v err=%v", current, err)
	}
	var payload model.ShopProductPayload
	if err := json.Unmarshal([]byte(current.GetConfigJson()), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	originalName := payload.Name
	payload.Name = "改名后的金币箱"
	body, _ := json.Marshal(payload)

	published, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", ConfigJson: string(body),
		ExpectedVersion: 1, Operator: "alice", ApprovalId: "AP1", Reason: "调价前改名", RequestId: "req-1",
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if published.GetVersion() != 2 || published.GetConfigType() != model.ConfigTypeShop {
		t.Fatalf("published entry = %+v", published)
	}
	latest, _ := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "shop_product", ConfigKey: "gold_item_box"})
	if latest.GetVersion() != 2 {
		t.Fatalf("latest version = %d, want 2", latest.GetVersion())
	}
	// 本实例内存缓存已刷新为 v2
	prods, _ := s.GetShopProducts(ctx, &configv1.GetShopProductsRequest{})
	found := false
	for _, p := range prods.GetProducts() {
		if p.GetProductId() == "gold_item_box" {
			found = true
			if p.GetName() != "改名后的金币箱" {
				t.Fatalf("cached product name = %s", p.GetName())
			}
		}
	}
	if !found {
		t.Fatal("gold_item_box missing from cache")
	}
	// 乐观锁冲突：仍以 expected_version=1 发布被拒绝
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", ConfigJson: string(body), ExpectedVersion: 1,
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("stale expected_version want Aborted, got %v", err)
	}

	// 回滚到 v1：复制为 v3，不删除/不改写 v2
	rolled, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", TargetVersion: 1,
		ExpectedVersion: 2, Operator: "bob", ApprovalId: "AP2", Reason: "恢复原名",
	})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rolled.GetVersion() != 3 {
		t.Fatalf("rollback version = %d, want 3", rolled.GetVersion())
	}
	var rolledPayload model.ShopProductPayload
	if err := json.Unmarshal([]byte(rolled.GetConfigJson()), &rolledPayload); err != nil {
		t.Fatalf("decode rollback: %v", err)
	}
	if rolledPayload.Name != originalName {
		t.Fatalf("rollback name = %q, want %q", rolledPayload.Name, originalName)
	}
	versions, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box",
	})
	if err != nil || len(versions.GetEntries()) != 3 {
		t.Fatalf("versions = %+v err=%v", versions.GetEntries(), err)
	}
	for i, want := range []int32{3, 2, 1} {
		if versions.GetEntries()[i].GetVersion() != want {
			t.Fatalf("version[%d] = %d, want %d", i, versions.GetEntries()[i].GetVersion(), want)
		}
	}
	// 分页游标 before_version=3 只返回 2、1
	older, err := s.ListConfigVersions(ctx, &configv1.AdminListConfigVersionsRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", BeforeVersion: 3, Limit: 1,
	})
	if err != nil || len(older.GetEntries()) != 1 || older.GetEntries()[0].GetVersion() != 2 {
		t.Fatalf("older versions = %+v err=%v", older.GetEntries(), err)
	}

	// 发布/回滚均写入 config_release 流水
	var releases []model.ConfigRelease
	if err := db.Order("id ASC").Find(&releases).Error; err != nil {
		t.Fatalf("load releases: %v", err)
	}
	if len(releases) != 2 {
		t.Fatalf("releases = %+v", releases)
	}
	if releases[0].Action != "publish" || releases[0].FromVersion != 1 || releases[0].ToVersion != 2 ||
		releases[0].Operator != "alice" || releases[0].ApprovalID != "AP1" || releases[0].Reason != "调价前改名" {
		t.Fatalf("publish release = %+v", releases[0])
	}
	if releases[1].Action != "rollback" || releases[1].FromVersion != 2 || releases[1].ToVersion != 3 ||
		releases[1].Operator != "bob" || releases[1].ApprovalID != "AP2" {
		t.Fatalf("rollback release = %+v", releases[1])
	}

	// 目标版本不存在 / 类型不支持 / 主键不匹配
	if _, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", TargetVersion: 99, ExpectedVersion: 3,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing target version want NotFound, got %v", err)
	}
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "unknown", ConfigKey: "k", ConfigJson: "{}", ExpectedVersion: 0,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown type want InvalidArgument, got %v", err)
	}
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "shop_product", ConfigKey: "gold_item_box", ConfigJson: `{"product_id":"other","name":"x","reward_json":"{}"}`,
		ExpectedVersion: 3,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("mismatched product_id want InvalidArgument, got %v", err)
	}
}

// TestPublishAndRollbackStageConfig 验证关卡配置继续使用 stage_config_version，版本只增不减且回滚复制旧内容。
func TestPublishAndRollbackStageConfig(t *testing.T) {
	s, db := newAdminTestService(t)
	ctx := context.Background()

	current, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "stage", ConfigKey: "1"})
	if err != nil || current.GetVersion() != 1 {
		t.Fatalf("initial stage = %+v err=%v", current, err)
	}
	var cfg engine.Config
	if err := json.Unmarshal([]byte(current.GetConfigJson()), &cfg); err != nil {
		t.Fatalf("decode stage: %v", err)
	}
	originalGold := cfg.StartGold
	cfg.StartGold = originalGold + 100
	body, _ := json.Marshal(cfg)

	published, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "stage", ConfigKey: "1", ConfigJson: string(body),
		ExpectedVersion: 1, Operator: "alice", ApprovalId: "AP-stage", Reason: "调整初始金币",
	})
	if err != nil {
		t.Fatalf("publish stage: %v", err)
	}
	if published.GetVersion() != 2 {
		t.Fatalf("stage published version = %d", published.GetVersion())
	}
	var publishedCfg engine.Config
	if err := json.Unmarshal([]byte(published.GetConfigJson()), &publishedCfg); err != nil {
		t.Fatalf("decode published stage: %v", err)
	}
	// 历史版本 JSON 内的 version 字段必须同步为新版本号，供战斗重放锁定
	if publishedCfg.Version != 2 || publishedCfg.StartGold != originalGold+100 {
		t.Fatalf("published stage config = version %d gold %d", publishedCfg.Version, publishedCfg.StartGold)
	}
	var verCount int64
	if err := db.Model(&model.StageConfigVersion{}).Where("stage_id = ?", 1).Count(&verCount).Error; err != nil || verCount != 2 {
		t.Fatalf("stage_config_version rows = %d err=%v", verCount, err)
	}
	// 关卡版本不写 config_version 表
	var genericCount int64
	if err := db.Model(&model.ConfigVersion{}).Where("config_type = ?", model.ConfigTypeStage).Count(&genericCount).Error; err != nil || genericCount != 0 {
		t.Fatalf("stage config leaked into config_version: %d err=%v", genericCount, err)
	}
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "stage", ConfigKey: "1", ConfigJson: string(body), ExpectedVersion: 1,
	}); status.Code(err) != codes.Aborted {
		t.Fatalf("stale stage expected_version want Aborted, got %v", err)
	}

	rolled, err := s.RollbackConfig(ctx, &configv1.AdminRollbackConfigRequest{
		ConfigType: "stage", ConfigKey: "1", TargetVersion: 1, ExpectedVersion: 2,
		Operator: "bob", ApprovalId: "AP-rollback",
	})
	if err != nil {
		t.Fatalf("rollback stage: %v", err)
	}
	if rolled.GetVersion() != 3 {
		t.Fatalf("rolled stage version = %d, want 3", rolled.GetVersion())
	}
	var rolledCfg engine.Config
	if err := json.Unmarshal([]byte(rolled.GetConfigJson()), &rolledCfg); err != nil {
		t.Fatalf("decode rolled stage: %v", err)
	}
	if rolledCfg.Version != 3 || rolledCfg.StartGold != originalGold {
		t.Fatalf("rolled stage config = version %d gold %d, want 3/%d", rolledCfg.Version, rolledCfg.StartGold, originalGold)
	}
	// 玩家读接口按版本号读取历史快照：v2 仍保留修改后的金币
	oldReply, err := s.GetStage(ctx, &configv1.GetStageRequest{StageId: 1, Version: 2})
	if err != nil || oldReply.GetVersion() != 2 {
		t.Fatalf("get historical stage = %+v err=%v", oldReply, err)
	}
	latestReply, err := s.GetStage(ctx, &configv1.GetStageRequest{StageId: 1})
	if err != nil || latestReply.GetVersion() != 3 {
		t.Fatalf("get latest stage = %+v err=%v", latestReply, err)
	}
	// stage_id 与 config_key 不一致时拒绝
	if _, err := s.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "stage", ConfigKey: "2", ConfigJson: string(body), ExpectedVersion: 1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("mismatched stage_id want InvalidArgument, got %v", err)
	}
}

// TestReloaderRefreshesOtherReplica 验证多副本场景下另一实例发布后，本实例通过轮询 config_release 热刷新。
func TestReloaderRefreshesOtherReplica(t *testing.T) {
	s1, db := newAdminTestService(t)
	ctx := context.Background()
	if err := s1.EnsureVersionBaseline(ctx); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	// 模拟另一副本：共享同库独立缓存，启动时已处于同一发布基线
	s2 := New(repo.New(db), zap.NewNop())
	if err := s2.Load(ctx); err != nil {
		t.Fatalf("load replica: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s2.RunReloader(runCtx, 10*time.Millisecond)
	}()
	defer func() {
		cancel()
		<-done
	}()

	body := `{"item_id":2,"name":"热刷新后的宝箱","description":"desc","effect_json":"{\"gold\":99}","enabled":true}`
	if _, err := s1.PublishConfig(ctx, &configv1.AdminPublishConfigRequest{
		ConfigType: "item", ConfigKey: "2", ConfigJson: body, ExpectedVersion: 1, Operator: "alice",
	}); err != nil {
		t.Fatalf("publish on replica1: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		got, err := s2.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "item", ConfigKey: "2"})
		if err == nil && got.GetVersion() == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replica2 did not refresh in time: %+v err=%v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 校验缓存读取接口也已更新（不是仅版本表变化）
	got, err := s2.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "item", ConfigKey: "2"})
	if err != nil || got.GetVersion() != 2 {
		t.Fatalf("replica2 get config = %+v err=%v", got, err)
	}
	var itemPayload model.ItemPayload
	if err := json.Unmarshal([]byte(got.GetConfigJson()), &itemPayload); err != nil || itemPayload.Name != "热刷新后的宝箱" {
		t.Fatalf("replica2 item payload = %+v err=%v", itemPayload, err)
	}
}

// TestReloadFailureKeepsOldCache 验证重载失败时保留旧内存缓存，不把线上配置清空。
func TestReloadFailureKeepsOldCache(t *testing.T) {
	s, db := newAdminTestService(t)
	ctx := context.Background()
	// 注入与任务 ID 101 冲突的成就，使重载校验失败
	if err := db.Create(&model.AchievementConfig{
		AchievementID: 101, Name: "冲突成就", Type: "battle_clear", Target: 1,
		RewardJSON: `{"gold":1}`, SortOrder: 99, Enabled: true, UpdatedAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("insert conflicting achievement: %v", err)
	}
	if err := s.Load(ctx); err == nil {
		t.Fatal("expected reload to fail on conflicting achievement id")
	}
	// 旧缓存仍然完整可用（至少玩家侧与配置查询接口正常返回种子内容）
	got, err := s.GetConfig(ctx, &configv1.AdminGetConfigRequest{ConfigType: "shop_product", ConfigKey: "gold_item_box"})
	if err != nil || got.GetVersion() != 0 {
		t.Fatalf("old cache should survive failed reload: %+v err=%v", got, err)
	}
	quests, err := s.ListQuests(ctx, &configv1.ListQuestsRequest{})
	if err != nil || len(quests.GetQuests()) == 0 {
		t.Fatalf("retention cache lost after failed reload: len=%d err=%v", len(quests.GetQuests()), err)
	}
}
