package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	configv1 "ngame/api/gen/go/config/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/player/repo"
	"ngame/pkg/config"
	"ngame/pkg/event"
)

// retentionConfigClient 是留存相关配置的 fake 客户端；测试可逐项覆盖返回内容。
type retentionConfigClient struct {
	configv1.ConfigClient
	signin       *configv1.SigninConfigInfo
	quests       []*configv1.QuestConfigInfo
	achievements []*configv1.AchievementConfigInfo
	guide        []*configv1.GuideStepInfo
}

func (f *retentionConfigClient) GetSigninConfig(context.Context, *configv1.GetSigninConfigRequest, ...grpc.CallOption) (*configv1.SigninConfigInfo, error) {
	if f.signin == nil {
		return &configv1.SigninConfigInfo{}, nil
	}
	return f.signin, nil
}

func (f *retentionConfigClient) ListQuests(context.Context, *configv1.ListQuestsRequest, ...grpc.CallOption) (*configv1.ListQuestsReply, error) {
	return &configv1.ListQuestsReply{Quests: f.quests}, nil
}

func (f *retentionConfigClient) ListAchievements(context.Context, *configv1.ListAchievementsRequest, ...grpc.CallOption) (*configv1.ListAchievementsReply, error) {
	return &configv1.ListAchievementsReply{Achievements: f.achievements}, nil
}

func (f *retentionConfigClient) GetGuideConfig(context.Context, *configv1.GetGuideConfigRequest, ...grpc.CallOption) (*configv1.GetGuideConfigReply, error) {
	return &configv1.GetGuideConfigReply{Steps: f.guide}, nil
}

// newRetentionService 构造带 SQLite 的 player 服务；时钟固定在周一便于验证周期切换。
func newRetentionService(t *testing.T, cfgCli configv1.ConfigClient) (*Service, *repo.Repository) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "player.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	inv := &idempotentInventory{counts: map[int32]int64{}, seen: map[string]bool{}}
	svc := New(r, nil, nil, cfgCli, inv, config.CacheConfig{}, zap.NewNop())
	cur := time.Date(2026, 3, 2, 10, 0, 0, 0, time.FixedZone("CST", 8*3600)) // 周一
	svc.now = func() time.Time { return cur }
	return svc, r
}

// TestPeriodKey 验证每日/每周/一次性周期键的确定性格式。
func TestPeriodKey(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	ts := time.Date(2026, 3, 2, 10, 0, 0, 0, loc)
	if got := periodKey("daily", ts); got != "daily:2026-03-02" {
		t.Fatalf("daily key = %q", got)
	}
	if got := periodKey("weekly", ts); got != "weekly:2026-W10" {
		t.Fatalf("weekly key = %q", got)
	}
	if got := periodKey("once", ts); got != "once" {
		t.Fatalf("once key = %q", got)
	}
}

// TestSigninDailyAndRetry 验证签到入账、重复签到幂等、连续签到与第 3 天额外奖励合并发放。
func TestSigninDailyAndRetry(t *testing.T) {
	cfgCli := &retentionConfigClient{
		signin: &configv1.SigninConfigInfo{
			CycleDays:         7,
			DailyRewardsJson:  `{"1":{"gold":100,"items":[{"item_id":1,"count":1}]},"2":{"gold":120},"3":{"gold":140,"items":[{"item_id":1,"count":1}]}}`,
			StreakRewardsJson: `{"3":{"diamond":20,"items":[{"item_id":1,"count":2}]}}`,
			Timezone:          "Asia/Shanghai",
			Enabled:           true,
		},
	}
	inv := &idempotentInventory{counts: map[int32]int64{}, seen: map[string]bool{}}
	svc, r := newRetentionService(t, cfgCli)
	svc.inventory = inv
	ctx := context.Background()

	rep, err := svc.Signin(ctx, &playerv1.SigninRequest{PlayerId: 1})
	if err != nil || !rep.GetOk() || rep.GetDuplicate() || rep.GetStreak() != 1 || rep.GetDayIndex() != 1 {
		t.Fatalf("first signin: rep=%+v err=%v", rep, err)
	}
	p, _ := r.GetPlayer(ctx, 1)
	if p.Gold != 100 || p.Exp != 0 {
		t.Fatalf("after first signin player gold=%d exp=%d", p.Gold, p.Exp)
	}
	if inv.counts[1] != 1 {
		t.Fatalf("item count after first signin = %d", inv.counts[1])
	}

	// 同日重试：duplicate=true 且不重复加金币/道具。
	rep, err = svc.Signin(ctx, &playerv1.SigninRequest{PlayerId: 1})
	if err != nil || !rep.GetOk() || !rep.GetDuplicate() || rep.GetStreak() != 1 {
		t.Fatalf("duplicate signin: rep=%+v err=%v", rep, err)
	}
	p, _ = r.GetPlayer(ctx, 1)
	if p.Gold != 100 || inv.counts[1] != 1 {
		t.Fatalf("duplicate signin credited again: gold=%d items=%d", p.Gold, inv.counts[1])
	}

	status, err := svc.GetSignin(ctx, &playerv1.GetSigninRequest{PlayerId: 1})
	if err != nil || !status.GetSignedToday() || status.GetStreak() != 1 || status.GetDayIndex() != 1 {
		t.Fatalf("get signin: %+v err=%v", status, err)
	}

	// 第二天。
	base := svc.now()
	svc.now = func() time.Time { return base.AddDate(0, 0, 1) }
	rep, err = svc.Signin(ctx, &playerv1.SigninRequest{PlayerId: 1})
	if err != nil || !rep.GetOk() || rep.GetDuplicate() || rep.GetStreak() != 2 || rep.GetDayIndex() != 2 {
		t.Fatalf("second day signin: rep=%+v err=%v", rep, err)
	}
	// 第三天：每日奖励 + streak 3 额外奖励合并，同道具累加 1+2=3。
	svc.now = func() time.Time { return base.AddDate(0, 0, 2) }
	rep, err = svc.Signin(ctx, &playerv1.SigninRequest{PlayerId: 1})
	if err != nil || !rep.GetOk() || rep.GetStreak() != 3 || rep.GetDayIndex() != 3 {
		t.Fatalf("third day signin: rep=%+v err=%v", rep, err)
	}
	if rep.GetDiamond() != 20 || rep.GetGold() != 140 {
		t.Fatalf("third day merged reward: gold=%d diamond=%d", rep.GetGold(), rep.GetDiamond())
	}
	if inv.counts[1] != 4 {
		t.Fatalf("third day merged item count = %d, want 4", inv.counts[1])
	}
	p, _ = r.GetPlayer(ctx, 1)
	if p.Gold != 360 || p.Diamond != 20 {
		t.Fatalf("after three days gold=%d diamond=%d", p.Gold, p.Diamond)
	}
}

// TestQuestEventsClaimAndPeriods 验证事件去重累计、周期切换重置、领奖幂等与未达成拒绝。
func TestQuestEventsClaimAndPeriods(t *testing.T) {
	cfgCli := &retentionConfigClient{
		signin: &configv1.SigninConfigInfo{Timezone: "Asia/Shanghai", CycleDays: 7, Enabled: true},
		quests: []*configv1.QuestConfigInfo{
			{QuestId: 101, Name: "每日通关", Type: "battle_clear", Target: 1, Period: "daily", RewardJson: `{"gold":50}`, Enabled: true},
			{QuestId: 102, Name: "每周通关", Type: "battle_clear", Target: 2, Period: "weekly", RewardJson: `{"diamond":5}`, Enabled: true},
			{QuestId: 103, Name: "每日登录", Type: "login", Target: 1, Period: "daily", RewardJson: `{"gold":10}`, Enabled: true},
			{QuestId: 104, Name: "每周购买", Type: "shop_purchase", Target: 1, Period: "weekly", RewardJson: `{"gold":20}`, Enabled: true},
			{QuestId: 105, Name: "每日消费", Type: "spend_gold", Target: 100, Period: "daily", RewardJson: `{"gold":30}`, Enabled: true},
			{QuestId: 106, Name: "每日充值", Type: "recharge", Target: 1, Period: "daily", RewardJson: `{"diamond":1}`, Enabled: true},
		},
	}
	svc, r := newRetentionService(t, cfgCli)
	ctx := context.Background()

	// 事件 1：通关并击杀，每日任务达成，周任务进度 1。
	if err := svc.applyBattleSettledProgress(ctx, event.BattleSettled{
		EventID: "battle:settled:b1", BattleID: "b1", PlayerID: 1, StageID: 1,
		Stars: 3, Won: true, Killed: 5, Verified: true,
	}); err != nil {
		t.Fatalf("handle battle event: %v", err)
	}
	// 同一 event_id 重投不重复累计。
	if err := svc.applyBattleSettledProgress(ctx, event.BattleSettled{
		EventID: "battle:settled:b1", BattleID: "b1", PlayerID: 1, StageID: 1,
		Stars: 3, Won: true, Killed: 5, Verified: true,
	}); err != nil {
		t.Fatalf("replay battle event: %v", err)
	}
	rep, err := svc.GetQuests(ctx, &playerv1.GetQuestsRequest{PlayerId: 1})
	if err != nil {
		t.Fatalf("get quests: %v", err)
	}
	byID := map[int32]*playerv1.QuestInfo{}
	for _, q := range rep.GetQuests() {
		byID[q.GetQuestId()] = q
	}
	if q := byID[101]; q.GetProgress() != 1 || !q.GetClaimable() || q.GetClaimed() {
		t.Fatalf("daily quest after dedup: %+v", q)
	}
	if q := byID[102]; q.GetProgress() != 1 || q.GetClaimable() {
		t.Fatalf("weekly quest progress: %+v", q)
	}

	// 未达成任务不能领奖。
	claim, err := svc.ClaimQuest(ctx, &playerv1.ClaimQuestRequest{PlayerId: 1, QuestId: 102})
	if err != nil || claim.GetOk() || claim.GetReason() == "" {
		t.Fatalf("claim incomplete quest: %+v err=%v", claim, err)
	}
	// 已达成任务领奖，重复领奖幂等且不重复加金币。
	claim, err = svc.ClaimQuest(ctx, &playerv1.ClaimQuestRequest{PlayerId: 1, QuestId: 101})
	if err != nil || !claim.GetOk() || claim.GetDuplicate() || claim.GetGold() != 50 {
		t.Fatalf("claim daily quest: %+v err=%v", claim, err)
	}
	claim, err = svc.ClaimQuest(ctx, &playerv1.ClaimQuestRequest{PlayerId: 1, QuestId: 101})
	if err != nil || !claim.GetOk() || !claim.GetDuplicate() {
		t.Fatalf("repeat claim daily quest: %+v err=%v", claim, err)
	}
	p, _ := r.GetPlayer(ctx, 1)
	if p.Gold != 50 {
		t.Fatalf("gold after quest claim = %d, want 50", p.Gold)
	}

	// 第二个战斗事件让周任务达成；同时触发登录/购买/消费/充值事件。
	if err := svc.applyBattleSettledProgress(ctx, event.BattleSettled{
		EventID: "battle:settled:b2", BattleID: "b2", PlayerID: 1, StageID: 1, Stars: 1, Won: true, Verified: true,
	}); err != nil {
		t.Fatalf("second battle event: %v", err)
	}
	if err := svc.HandlePlayerLogin(ctx, event.PlayerLogin{EventID: "player:login:1:1", PlayerID: 1}); err != nil {
		t.Fatalf("login event: %v", err)
	}
	if err := svc.HandleShopPurchased(ctx, event.ShopPurchased{EventID: "shop:purchased:o1", OrderID: "o1", PlayerID: 1, Currency: "gold", Price: 100}); err != nil {
		t.Fatalf("shop purchased event: %v", err)
	}
	if err := svc.HandlePaymentSucceeded(ctx, event.PaymentSucceeded{EventID: "payment:p1", OrderID: "p1", PlayerID: 1}); err != nil {
		t.Fatalf("payment event: %v", err)
	}
	rep, _ = svc.GetQuests(ctx, &playerv1.GetQuestsRequest{PlayerId: 1})
	byID = map[int32]*playerv1.QuestInfo{}
	for _, q := range rep.GetQuests() {
		byID[q.GetQuestId()] = q
	}
	for _, id := range []int32{103, 104, 105, 106} {
		if q := byID[id]; q == nil || !q.GetClaimable() {
			t.Fatalf("quest %d should be claimable: %+v", id, q)
		}
	}
	if q := byID[102]; !q.GetClaimable() || q.GetProgress() != 2 {
		t.Fatalf("weekly quest should be claimable: %+v", q)
	}
	// 周任务领奖后跨天：每日任务出现新周期（进度归零），周任务保持已领。
	base := svc.now()
	svc.now = func() time.Time { return base.AddDate(0, 0, 1) }
	rep, _ = svc.GetQuests(ctx, &playerv1.GetQuestsRequest{PlayerId: 1})
	byID = map[int32]*playerv1.QuestInfo{}
	for _, q := range rep.GetQuests() {
		byID[q.GetQuestId()] = q
	}
	if q := byID[101]; q.GetProgress() != 0 || q.GetPeriodKey() != "daily:2026-03-03" || q.GetClaimed() {
		t.Fatalf("daily quest should reset next day: %+v", q)
	}
	if q := byID[102]; q.GetProgress() != 2 || q.GetPeriodKey() != "weekly:2026-W10" {
		t.Fatalf("weekly quest should persist within week: %+v", q)
	}
	// 跨周后周任务归零，可重新累计。
	svc.now = func() time.Time { return base.AddDate(0, 0, 7) }
	rep, _ = svc.GetQuests(ctx, &playerv1.GetQuestsRequest{PlayerId: 1})
	for _, q := range rep.GetQuests() {
		if q.GetQuestId() == 102 && (q.GetProgress() != 0 || q.GetPeriodKey() != "weekly:2026-W11") {
			t.Fatalf("weekly quest should reset next week: %+v", q)
		}
	}
}

// TestAchievementsAndGuide 验证成就累计、幂等领奖，以及引导顺序推进与奖励幂等。
func TestAchievementsAndGuide(t *testing.T) {
	cfgCli := &retentionConfigClient{
		signin: &configv1.SigninConfigInfo{Timezone: "Asia/Shanghai", CycleDays: 7, Enabled: true},
		achievements: []*configv1.AchievementConfigInfo{
			{AchievementId: 2001, Name: "累计通关", Type: "battle_clear", Target: 2, RewardJson: `{"diamond":10}`, Enabled: true},
			{AchievementId: 2002, Name: "累计消费", Type: "spend_gold", Target: 100, RewardJson: `{"gold":20}`, Enabled: true},
		},
		guide: []*configv1.GuideStepInfo{
			{Step: 1, Title: "第一步", RewardJson: `{}`, Enabled: true},
			{Step: 2, Title: "第二步", RewardJson: `{"gold":50}`, Enabled: true},
			{Step: 3, Title: "第三步", RewardJson: `{"gold":80}`, Enabled: true},
		},
	}
	svc, r := newRetentionService(t, cfgCli)
	ctx := context.Background()

	for _, id := range []string{"b1", "b2"} {
		if err := svc.applyBattleSettledProgress(ctx, event.BattleSettled{
			EventID: "battle:settled:" + id, BattleID: id, PlayerID: 2, StageID: 1, Stars: 3, Won: true, Verified: true,
		}); err != nil {
			t.Fatalf("battle event %s: %v", id, err)
		}
	}
	if err := svc.HandleShopPurchased(ctx, event.ShopPurchased{EventID: "shop:purchased:o1", OrderID: "o1", PlayerID: 2, Currency: "gold", Price: 100}); err != nil {
		t.Fatalf("shop purchased event: %v", err)
	}
	list, err := svc.GetAchievements(ctx, &playerv1.GetAchievementsRequest{PlayerId: 2})
	if err != nil {
		t.Fatalf("get achievements: %v", err)
	}
	if len(list.GetAchievements()) != 2 {
		t.Fatalf("achievements len = %d", len(list.GetAchievements()))
	}
	for _, a := range list.GetAchievements() {
		if a.GetProgress() != a.GetTarget() || !a.GetClaimable() || a.GetClaimed() {
			t.Fatalf("achievement should be claimable: %+v", a)
		}
	}
	claim, err := svc.ClaimAchievement(ctx, &playerv1.ClaimAchievementRequest{PlayerId: 2, AchievementId: 2001})
	if err != nil || !claim.GetOk() || claim.GetDuplicate() || claim.GetDiamond() != 10 {
		t.Fatalf("claim achievement: %+v err=%v", claim, err)
	}
	claim, err = svc.ClaimAchievement(ctx, &playerv1.ClaimAchievementRequest{PlayerId: 2, AchievementId: 2001})
	if err != nil || !claim.GetOk() || !claim.GetDuplicate() {
		t.Fatalf("repeat claim achievement: %+v err=%v", claim, err)
	}
	if claim, _ = svc.ClaimAchievement(ctx, &playerv1.ClaimAchievementRequest{PlayerId: 2, AchievementId: 9999}); claim != nil {
		t.Fatal("unknown achievement should error")
	}
	p, _ := r.GetPlayer(ctx, 2)
	if p.Diamond != 10 {
		t.Fatalf("diamond after achievement claim = %d, want 10", p.Diamond)
	}

	// 引导：跳过第 2 步失败，顺序推进发放一次奖励。
	resp, err := svc.AdvanceGuide(ctx, &playerv1.AdvanceGuideRequest{PlayerId: 2, Step: 3})
	if err != nil || resp.GetOk() || resp.GetReason() == "" {
		t.Fatalf("skip guide step: %+v err=%v", resp, err)
	}
	for i := 1; i <= 3; i++ {
		resp, err = svc.AdvanceGuide(ctx, &playerv1.AdvanceGuideRequest{PlayerId: 2})
		if err != nil || !resp.GetOk() || resp.GetStep() != int32(i) || resp.GetDuplicate() {
			t.Fatalf("advance guide step %d: %+v err=%v", i, resp, err)
		}
	}
	// 已完成后再推进为幂等 duplicate。
	resp, err = svc.AdvanceGuide(ctx, &playerv1.AdvanceGuideRequest{PlayerId: 2})
	if err != nil || !resp.GetOk() || !resp.GetDuplicate() || resp.GetStep() != 3 {
		t.Fatalf("repeat advance guide: %+v err=%v", resp, err)
	}
	guide, err := svc.GetGuide(ctx, &playerv1.GetGuideRequest{PlayerId: 2})
	if err != nil || guide.GetCurrentStep() != 3 || !guide.GetCompleted() {
		t.Fatalf("get guide: %+v err=%v", guide, err)
	}
	p, _ = r.GetPlayer(ctx, 2)
	if p.Gold != 130 { // 50 + 80
		t.Fatalf("gold after guide = %d, want 130", p.Gold)
	}
}
