package service

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/social/model"
	"ngame/internal/social/repo"
	socialstore "ngame/internal/social/store"
	"ngame/internal/testkit"
	"ngame/pkg/event"
)

// bossReq 构造一个可通过校验的世界 Boss 创建请求，测试按需覆盖字段。
func bossReq(d *testDeps) *socialv1.AdminCreateBossRequest {
	now := d.fixedNow.Unix()
	return &socialv1.AdminCreateBossRequest{
		Scope: "world", Name: "测试Boss", Level: 1, MaxHp: 100, StageId: 1,
		DamageBase: 10, DamagePerStar: 5, DamagePerKill: 2, WinBonus: 3,
		MaxChallengesPerDay: 2, StartAt: now - 10, EndAt: now + 3600,
	}
}

// TestBossRewardHelpers 验证 Boss 奖励 JSON 解析校验、排行奖励匹配与伤害公式计算。
func TestBossRewardHelpers(t *testing.T) {
	// 空字符串视为空奖励
	if r, err := parseBossReward("  "); err != nil || !r.isEmpty() {
		t.Fatalf("empty reward unexpected: %+v err=%v", r, err)
	}
	if _, err := parseBossReward("{bad"); err == nil {
		t.Fatal("malformed reward should fail")
	}
	if _, err := parseBossReward(`{"gold":-1}`); err == nil {
		t.Fatal("negative gold should fail")
	}
	if _, err := parseBossReward(`{"items":[{"item_id":0,"count":1}]}`); err == nil {
		t.Fatal("invalid item should fail")
	}
	r, err := parseBossReward(`{"gold":10,"diamond":2,"exp":3,"stamina":4,"items":[{"item_id":7,"count":2}]}`)
	if err != nil || r.isEmpty() || r.Gold != 10 || r.Diamond != 2 || r.Exp != 3 || r.Stamina != 4 || len(r.Items) != 1 || r.Items[0].ItemID != 7 || r.Items[0].Count != 2 {
		t.Fatalf("valid reward unexpected: %+v err=%v", r, err)
	}

	if _, err := parseRankRewards("{bad"); err == nil {
		t.Fatal("malformed rank rewards should fail")
	}
	if _, err := parseRankRewards(`{"1":{"gold":-5}}`); err == nil {
		t.Fatal("negative rank reward should fail")
	}
	rewards, err := parseRankRewards(`{"1":{"gold":100},"2-4":{"diamond":50},"default":{"stamina":5}}`)
	if err != nil {
		t.Fatalf("parse rank rewards: %v", err)
	}
	if rw, ok := rankRewardFor(rewards, 1); !ok || rw.Gold != 100 {
		t.Fatalf("rank 1 unexpected: %+v ok=%v", rw, ok)
	}
	if rw, ok := rankRewardFor(rewards, 3); !ok || rw.Diamond != 50 {
		t.Fatalf("rank 3 unexpected: %+v ok=%v", rw, ok)
	}
	if rw, ok := rankRewardFor(rewards, 9); !ok || rw.Stamina != 5 {
		t.Fatalf("default rank unexpected: %+v ok=%v", rw, ok)
	}
	if _, ok := rankRewardFor(map[string]bossReward{}, 1); ok {
		t.Fatal("empty rank rewards should not match")
	}
	// 精确 key 优先于区间
	pref, _ := parseRankRewards(`{"2":{"gold":1},"1-3":{"gold":2}}`)
	if rw, _ := rankRewardFor(pref, 2); rw.Gold != 1 {
		t.Fatalf("exact key should win over range: %+v", rw)
	}

	boss := &model.BossInstance{DamageBase: 10, DamagePerStar: 5, DamagePerKill: 2, WinBonus: 3}
	if got := calculateBossDamage(boss, 3, 1, true); got != 30 {
		t.Fatalf("damage formula got %d want 30", got)
	}
	if got := calculateBossDamage(boss, 3, 1, false); got != 27 {
		t.Fatalf("lost damage formula got %d want 27", got)
	}
	neg := *boss
	neg.DamageBase = -100
	if got := calculateBossDamage(&neg, 0, 0, false); got != 0 {
		t.Fatalf("negative damage should clamp to 0, got %d", got)
	}
}

// TestAdminCreateBossValidationAndAudit 验证 Boss 创建参数校验、权限二次鉴权、审计与可见性。
func TestAdminCreateBossValidationAndAudit(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002)
	d.admin.perms[6001] = map[string]bool{"social:write": true, "social:read": true}
	d.admin.perms[6002] = map[string]bool{"social:read": true}

	// 无写权限被服务端二次鉴权拒绝
	req := bossReq(d)
	req.OperatorId = 6002
	req.Operator = "reader"
	if _, err := d.svc.AdminCreateBoss(ctx, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("create without write perm want PermissionDenied, got %v", err)
	}

	// 参数校验用例逐项覆盖
	badCases := []struct {
		name string
		mod  func(r *socialv1.AdminCreateBossRequest)
		code codes.Code
	}{
		{"bad scope", func(r *socialv1.AdminCreateBossRequest) { r.Scope = "solo" }, codes.InvalidArgument},
		{"guild missing id", func(r *socialv1.AdminCreateBossRequest) { r.Scope = "guild" }, codes.InvalidArgument},
		{"world with guild id", func(r *socialv1.AdminCreateBossRequest) { r.GuildId = 1 }, codes.InvalidArgument},
		{"empty name", func(r *socialv1.AdminCreateBossRequest) { r.Name = "  " }, codes.InvalidArgument},
		{"level zero", func(r *socialv1.AdminCreateBossRequest) { r.Level = 0 }, codes.InvalidArgument},
		{"max hp zero", func(r *socialv1.AdminCreateBossRequest) { r.MaxHp = 0 }, codes.InvalidArgument},
		{"stage zero", func(r *socialv1.AdminCreateBossRequest) { r.StageId = 0 }, codes.InvalidArgument},
		{"negative damage", func(r *socialv1.AdminCreateBossRequest) { r.DamageBase = -1 }, codes.InvalidArgument},
		{"zero damage formula", func(r *socialv1.AdminCreateBossRequest) {
			r.DamageBase, r.DamagePerStar, r.DamagePerKill, r.WinBonus = 0, 0, 0, 0
		}, codes.InvalidArgument},
		{"negative daily limit", func(r *socialv1.AdminCreateBossRequest) { r.MaxChallengesPerDay = -1 }, codes.InvalidArgument},
		{"missing start", func(r *socialv1.AdminCreateBossRequest) { r.StartAt = 0 }, codes.InvalidArgument},
		{"end before start", func(r *socialv1.AdminCreateBossRequest) { r.EndAt = r.StartAt }, codes.InvalidArgument},
		{"end in past", func(r *socialv1.AdminCreateBossRequest) {
			r.StartAt = d.fixedNow.Unix() - 100
			r.EndAt = d.fixedNow.Unix() - 1
		}, codes.InvalidArgument},
		{"bad participation reward", func(r *socialv1.AdminCreateBossRequest) { r.ParticipationRewardJson = "{" }, codes.InvalidArgument},
		{"bad rank reward", func(r *socialv1.AdminCreateBossRequest) { r.RankRewardsJson = `{"1":{"gold":-1}}` }, codes.InvalidArgument},
		{"bad last hit reward", func(r *socialv1.AdminCreateBossRequest) { r.LastHitRewardJson = `{"items":[]` }, codes.InvalidArgument},
	}
	for _, tc := range badCases {
		r := bossReq(d)
		tc.mod(r)
		if _, err := d.svc.AdminCreateBoss(ctx, r); status.Code(err) != tc.code {
			t.Fatalf("%s: code=%v want %v (err=%v)", tc.name, status.Code(err), tc.code, err)
		}
	}
	// 公会不存在
	gReq := bossReq(d)
	gReq.Scope = "guild"
	gReq.GuildId = 999
	if _, err := d.svc.AdminCreateBoss(ctx, gReq); status.Code(err) != codes.NotFound {
		t.Fatalf("missing guild want NotFound, got %v", err)
	}

	// 正常创建：写入审计（真实操作人/operator_id/request_id）并可查询
	req = bossReq(d)
	req.OperatorId = 6001
	req.Operator = "admin1"
	req.RequestId = "boss-req-1"
	req.Reason = "活动开启"
	req.ParticipationRewardJson = `{"stamina":7}`
	created, err := d.svc.AdminCreateBoss(ctx, req)
	if err != nil || created.GetBossId() == "" || created.GetHp() != 100 || created.GetStatus() != repo.BossStatusActive {
		t.Fatalf("create boss unexpected: %+v err=%v", created, err)
	}
	var createAudit *fakeAudit
	for _, a := range d.admin.audits {
		if a.GetAction() == "social.boss.create" && a.GetOperatorId() == 6001 {
			createAudit = &fakeAudit{action: a.GetAction(), operator: a.GetOperator(), operatorID: a.GetOperatorId(), requestID: a.GetRequestId(), params: a.GetParamsJson()}
		}
	}
	if createAudit == nil || createAudit.operator != "admin1" || createAudit.requestID != "boss-req-1" {
		t.Fatalf("create audit unexpected: %+v", createAudit)
	}
	// 世界 Boss 对所有玩家可见；公会 Boss 仅本公会可见
	list, err := d.svc.ListBosses(ctx, &socialv1.ListBossesRequest{PlayerId: 1001})
	if err != nil || len(list.GetBosses()) != 1 || list.GetBosses()[0].GetBossId() != created.GetBossId() {
		t.Fatalf("list world bosses unexpected: %+v err=%v", list, err)
	}
	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "Boss公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	gReq = bossReq(d)
	gReq.Scope = "guild"
	gReq.GuildId = guild.GetId()
	gboss, err := d.svc.AdminCreateBoss(ctx, gReq)
	if err != nil {
		t.Fatalf("create guild boss: %v", err)
	}
	if _, err := d.svc.GetBoss(ctx, &socialv1.GetBossRequest{PlayerId: 1002, BossId: gboss.GetBossId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stranger get guild boss want PermissionDenied, got %v", err)
	}
	if got, err := d.svc.GetBoss(ctx, &socialv1.GetBossRequest{PlayerId: 1001, BossId: gboss.GetBossId()}); err != nil || got.GetBossId() != gboss.GetBossId() {
		t.Fatalf("member get guild boss unexpected: %+v err=%v", got, err)
	}
	// 管理端列表状态过滤与读鉴权
	if _, err := d.svc.AdminListBosses(ctx, &socialv1.AdminListBossesRequest{Status: "bad", OperatorId: 6001, Operator: "admin1"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad status want InvalidArgument, got %v", err)
	}
	alist, err := d.svc.AdminListBosses(ctx, &socialv1.AdminListBossesRequest{Status: repo.BossStatusActive, OperatorId: 6002, Operator: "reader"})
	if err != nil || len(alist.GetBosses()) != 2 {
		t.Fatalf("admin list bosses unexpected: %+v err=%v", alist, err)
	}
}

// TestStartBossChallenge 验证 Boss 挑战状态/时间窗/每日限额、Redis 配额归还与 battle 错误映射。
func TestStartBossChallenge(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001)
	d.svc.store = socialstore.New(testkit.NewFakeRedis())

	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 0, BossId: "x"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing player want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: "missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing boss want NotFound, got %v", err)
	}
	req := bossReq(d)
	req.MaxChallengesPerDay = 2
	boss, err := d.svc.AdminCreateBoss(ctx, req)
	if err != nil {
		t.Fatalf("create boss: %v", err)
	}
	// 未开始与已结束窗口
	d.fixedNow = d.fixedNow.Add(-time.Hour)
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("not started boss want FailedPrecondition, got %v", err)
	}
	d.fixedNow = d.fixedNow.Add(2 * time.Hour)
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ended boss want FailedPrecondition, got %v", err)
	}
	d.fixedNow = d.fixedNow.Add(-time.Hour)

	// battle 服务未配置
	savedBattle := d.svc.battle
	d.svc.battle = nil
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()}); status.Code(err) != codes.Unavailable {
		t.Fatalf("nil battle want Unavailable, got %v", err)
	}
	d.svc.battle = savedBattle

	// 正常开始：透传 BossId/ChallengeId/StageId 并记录挑战
	started, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()})
	if err != nil || started.GetBattleId() != "battle-test-1" || started.GetBossId() != boss.GetBossId() || started.GetChallengeId() == "" {
		t.Fatalf("start boss unexpected: %+v err=%v", started, err)
	}
	if d.battle.lastReq.GetBossId() != boss.GetBossId() || d.battle.lastReq.GetChallengeId() != started.GetChallengeId() || d.battle.lastReq.GetStageId() != 1 {
		t.Fatalf("battle start request unexpected: %+v", d.battle.lastReq)
	}
	// 第二次允许
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()}); err != nil {
		t.Fatalf("second start: %v", err)
	}
	// 第三次超过每日次数
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss.GetBossId()}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("third start want ResourceExhausted, got %v", err)
	}
	// 开局失败（battle 明确业务拒绝）时归还 Redis 配额，DB 无新增挑战记录
	req2 := bossReq(d)
	req2.MaxChallengesPerDay = 1
	boss2, err := d.svc.AdminCreateBoss(ctx, req2)
	if err != nil {
		t.Fatalf("create boss2: %v", err)
	}
	d.battle.err = status.Error(codes.FailedPrecondition, "stage locked")
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss2.GetBossId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("battle rejected want FailedPrecondition, got %v", err)
	}
	// 未知错误被折叠为 Unavailable，避免泄露内部错误
	d.battle.err = status.Error(codes.Internal, "boom")
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss2.GetBossId()}); status.Code(err) != codes.Unavailable {
		t.Fatalf("battle internal error want Unavailable, got %v", err)
	}
	// 配额已归还：恢复正常后仍可挑战一次
	d.battle.err = nil
	count, err := d.repo.CountBossChallengesByDate(ctx, boss2.GetBossId(), 1001, d.svc.today())
	if err != nil || count != 0 {
		t.Fatalf("failed starts should not persist challenges: count=%d err=%v", count, err)
	}
	if _, err := d.svc.StartBossChallenge(ctx, &socialv1.StartBossChallengeRequest{PlayerId: 1001, BossId: boss2.GetBossId()}); err != nil {
		t.Fatalf("start after quota released: %v", err)
	}
}

// TestHandleBattleSettledAndAutoSettle 验证仅已验证事件累计伤害、battle_id 幂等、Redis 同步/降级与击杀自动结算。
func TestHandleBattleSettledAndAutoSettle(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002)
	fr := testkit.NewFakeRedis()
	d.svc.store = socialstore.New(fr)

	req := bossReq(d)
	req.MaxHp = 100
	req.ParticipationRewardJson = `{"stamina":7}`
	req.RankRewardsJson = `{"1":{"gold":11},"default":{"stamina":2}}`
	req.LastHitRewardJson = `{"stamina":5}`
	boss, err := d.svc.AdminCreateBoss(ctx, req)
	if err != nil {
		t.Fatalf("create boss: %v", err)
	}
	evt := event.BattleSettled{
		BattleID: "battle-1", PlayerID: 1001, StageID: 1, Stars: 3, Killed: 1,
		Won: true, Verified: true, BossID: boss.GetBossId(), ChallengeID: "c1",
	}
	// 未验证事件被忽略
	unverified := evt
	unverified.Verified = false
	if err := d.svc.HandleBattleSettled(ctx, unverified); err != nil {
		t.Fatalf("unverified event: %v", err)
	}
	stored, _ := d.repo.GetBoss(ctx, boss.GetBossId())
	if stored.HP != 100 {
		t.Fatalf("unverified event should not damage boss: hp=%d", stored.HP)
	}
	// 验证通过事件：10 + 3*5 + 1*2 + 3 = 30
	if err := d.svc.HandleBattleSettled(ctx, evt); err != nil {
		t.Fatalf("handle settled: %v", err)
	}
	stored, _ = d.repo.GetBoss(ctx, boss.GetBossId())
	if stored.HP != 70 {
		t.Fatalf("boss hp after damage=%d want 70", stored.HP)
	}
	// 相同 battle_id 重投幂等
	if err := d.svc.HandleBattleSettled(ctx, evt); err != nil {
		t.Fatalf("duplicate settled: %v", err)
	}
	stored, _ = d.repo.GetBoss(ctx, boss.GetBossId())
	if stored.HP != 70 {
		t.Fatalf("duplicate event should be idempotent: hp=%d", stored.HP)
	}
	// Redis 排行与 HP 快照已同步；详情优先展示更小 HP
	rank, err := d.svc.ListBossRank(ctx, &socialv1.ListBossRankRequest{BossId: boss.GetBossId()})
	if err != nil || len(rank.GetEntries()) != 1 || rank.GetEntries()[0].GetPlayerId() != 1001 || rank.GetEntries()[0].GetDamage() != 30 {
		t.Fatalf("redis rank unexpected: %+v err=%v", rank, err)
	}
	// Redis 故障时伤害仍落 DB，排行回退 DB 聚合
	fr.Err = status.Error(codes.Unavailable, "redis down")
	evt2 := evt
	evt2.BattleID = "battle-2"
	if err := d.svc.HandleBattleSettled(ctx, evt2); err != nil {
		t.Fatalf("handle settled with redis down: %v", err)
	}
	stored, _ = d.repo.GetBoss(ctx, boss.GetBossId())
	if stored.HP != 40 {
		t.Fatalf("hp after second damage=%d want 40", stored.HP)
	}
	rank, err = d.svc.ListBossRank(ctx, &socialv1.ListBossRankRequest{BossId: boss.GetBossId()})
	if err != nil || len(rank.GetEntries()) != 1 || rank.GetEntries()[0].GetDamage() != 60 {
		t.Fatalf("db fallback rank unexpected: %+v err=%v", rank, err)
	}
	fr.Err = nil

	// 击杀自动结算：继续造成 40+ 伤害后 HP 归零并立即结算发奖
	evt3 := evt
	evt3.BattleID = "battle-3"
	evt3.Stars = 5
	evt3.Killed = 2
	if err := d.svc.HandleBattleSettled(ctx, evt3); err != nil {
		t.Fatalf("killing blow: %v", err)
	}
	// 10+25+4+3=42 > 40，HP 归零触发自动结算
	stored, _ = d.repo.GetBoss(ctx, boss.GetBossId())
	if stored.Status != repo.BossStatusSettled || stored.HP != 0 {
		t.Fatalf("boss should auto settle on kill: status=%s hp=%d", stored.Status, stored.HP)
	}
	if got := d.wallet.balance(1001, "stamina"); got != 7+5 {
		t.Fatalf("participation+last_hit stamina=%d want 12", got)
	}
	if got := d.wallet.balance(1001, "gold"); got != 11 {
		t.Fatalf("rank gold=%d want 11", got)
	}
	// 已结算 Boss 不再接受后续伤害
	evt4 := evt
	evt4.BattleID = "battle-4"
	if err := d.svc.HandleBattleSettled(ctx, evt4); err != nil {
		t.Fatalf("event after settled: %v", err)
	}
	if got := d.wallet.balance(1001, "stamina"); got != 12 {
		t.Fatalf("settled boss should ignore damage, stamina=%d", got)
	}
	// 非公会成员不能伤害公会 Boss
	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "伤害公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	gReq := bossReq(d)
	gReq.Scope = "guild"
	gReq.GuildId = guild.GetId()
	gboss, err := d.svc.AdminCreateBoss(ctx, gReq)
	if err != nil {
		t.Fatalf("create guild boss: %v", err)
	}
	gevt := evt
	gevt.BattleID = "battle-g1"
	gevt.PlayerID = 1002
	gevt.BossID = gboss.GetBossId()
	if err := d.svc.HandleBattleSettled(ctx, gevt); err != nil {
		t.Fatalf("stranger damage event: %v", err)
	}
	gstored, _ := d.repo.GetBoss(ctx, gboss.GetBossId())
	if gstored.HP != 100 {
		t.Fatalf("stranger should not damage guild boss: hp=%d", gstored.HP)
	}
}

// TestAdminSettleBossAndRetry 验证超时结算不发最后一击奖、幂等与审计、奖励发放失败由后台重试补齐且不重复到账。
func TestAdminSettleBossAndRetry(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001)
	d.admin.perms[6001] = map[string]bool{"social:write": true, "social:read": true}

	// 仍可挑战时不允许结算
	req := bossReq(d)
	req.MaxHp = 1000
	req.EndAt = d.fixedNow.Unix() + 60
	req.ParticipationRewardJson = `{"stamina":3,"exp":10,"items":[{"item_id":5,"count":2}]}`
	req.RankRewardsJson = `{"1":{"gold":20}}`
	req.LastHitRewardJson = `{"diamond":99}`
	boss, err := d.svc.AdminCreateBoss(ctx, req)
	if err != nil {
		t.Fatalf("create boss: %v", err)
	}
	if _, err := d.svc.AdminSettleBoss(ctx, &socialv1.AdminSettleBossRequest{BossId: boss.GetBossId(), OperatorId: 6001, Operator: "admin1"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settle active boss want FailedPrecondition, got %v", err)
	}
	// 写入一笔已验证伤害；Boss 未死亡，超时结算不应发最后一击奖
	evt := event.BattleSettled{
		BattleID: "battle-t1", PlayerID: 1001, Stars: 3, Killed: 1, Won: true,
		Verified: true, BossID: boss.GetBossId(),
	}
	if err := d.svc.HandleBattleSettled(ctx, evt); err != nil {
		t.Fatalf("apply damage: %v", err)
	}
	d.admin.perms[6002] = map[string]bool{"social:read": true}
	if _, err := d.svc.AdminSettleBoss(ctx, &socialv1.AdminSettleBossRequest{BossId: boss.GetBossId(), OperatorId: 6002, Operator: "reader"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("settle without write perm want PermissionDenied, got %v", err)
	}
	// 到达结束时间后管理端首次结算成功
	d.fixedNow = d.fixedNow.Add(2 * time.Minute)
	first, err := d.svc.AdminSettleBoss(ctx, &socialv1.AdminSettleBossRequest{
		BossId: boss.GetBossId(), OperatorId: 6001, Operator: "admin1", Reason: "手动收尾", RequestId: "settle-1",
	})
	if err != nil || first.GetDuplicate() || !first.GetOk() || first.GetStatus() != repo.BossStatusSettled {
		t.Fatalf("first settle unexpected: %+v err=%v", first, err)
	}
	// 已结算后重复调用幂等返回 duplicate=true
	dup, err := d.svc.AdminSettleBoss(ctx, &socialv1.AdminSettleBossRequest{
		BossId: boss.GetBossId(), OperatorId: 0, Operator: "admin token", RequestId: "settle-2",
	})
	if err != nil || !dup.GetDuplicate() || !dup.GetOk() || dup.GetStatus() != repo.BossStatusSettled {
		t.Fatalf("duplicate settle unexpected: %+v err=%v", dup, err)
	}
	// 超时结算：参与奖 + 排行奖，无最后一击奖
	if got := d.wallet.balance(1001, "stamina"); got != 3 {
		t.Fatalf("participation stamina=%d want 3", got)
	}
	if got := d.wallet.balance(1001, "gold"); got != 20 {
		t.Fatalf("rank gold=%d want 20", got)
	}
	if got := d.wallet.balance(1001, "diamond"); got != 0 {
		t.Fatalf("timeout settle should not grant last hit reward, diamond=%d", got)
	}
	if len(d.player.rewards) != 1 || d.player.rewards[0].GetExp() != 10 {
		t.Fatalf("exp reward unexpected: %+v", d.player.rewards)
	}
	if len(d.inventory.items) != 1 || d.inventory.items[0].GetItemId() != 5 || d.inventory.items[0].GetCount() != 2 {
		t.Fatalf("item reward unexpected: %+v", d.inventory.items)
	}
	// 审计记录真实操作人与请求 ID
	found := false
	for _, a := range d.admin.audits {
		if a.GetAction() == "social.boss.settle" && a.GetOperatorId() == 6001 && a.GetRequestId() == "settle-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("settle audit missing: %+v", d.admin.audits)
	}

	// 奖励发放失败：结算仍完成但奖励待重试，后台任务重试后补齐且幂等
	req2 := bossReq(d)
	req2.MaxHp = 30
	req2.EndAt = d.fixedNow.Unix() + 120
	req2.ParticipationRewardJson = `{"stamina":4}`
	req2.RankRewardsJson = ""
	req2.LastHitRewardJson = ""
	boss2, err := d.svc.AdminCreateBoss(ctx, req2)
	if err != nil {
		t.Fatalf("create boss2: %v", err)
	}
	d.wallet.creditErr = status.Error(codes.Unavailable, "wallet down")
	// 击杀触发自动结算，钱包故障不影响结算落库
	evt2 := event.BattleSettled{
		BattleID: "battle-t2", PlayerID: 1001, Stars: 5, Killed: 2, Won: true,
		Verified: true, BossID: boss2.GetBossId(),
	}
	if err := d.svc.HandleBattleSettled(ctx, evt2); err != nil {
		t.Fatalf("kill with wallet down: %v", err)
	}
	stored2, _ := d.repo.GetBoss(ctx, boss2.GetBossId())
	if stored2.Status != repo.BossStatusSettled {
		t.Fatalf("boss2 should be settled even if reward fails: %s", stored2.Status)
	}
	if got := d.wallet.balance(1001, "stamina"); got != 3 {
		t.Fatalf("failed credit should not add stamina: %d", got)
	}
	// 后台任务重试补齐奖励
	d.wallet.creditErr = nil
	d.svc.RunBossSettlementOnce(ctx)
	if got := d.wallet.balance(1001, "stamina"); got != 7 {
		t.Fatalf("retried reward stamina=%d want 7", got)
	}
	// 再次运行后台任务不会重复到账
	creditsBefore := len(d.wallet.credits)
	d.svc.RunBossSettlementOnce(ctx)
	if got := d.wallet.balance(1001, "stamina"); got != 7 || len(d.wallet.credits) != creditsBefore {
		t.Fatalf("retry should be idempotent: stamina=%d credits=%d->%d", got, creditsBefore, len(d.wallet.credits))
	}

	// 后台超时结算：把 boss2 结束时间设到过去并新建未结算 Boss 验证
	req3 := bossReq(d)
	req3.MaxHp = 500
	req3.EndAt = d.fixedNow.Unix() + 5
	req3.ParticipationRewardJson = `{"gold":1}`
	req3.RankRewardsJson = ""
	req3.LastHitRewardJson = ""
	boss3, err := d.svc.AdminCreateBoss(ctx, req3)
	if err != nil {
		t.Fatalf("create boss3: %v", err)
	}
	d.fixedNow = d.fixedNow.Add(10 * time.Second)
	d.svc.RunBossSettlementOnce(ctx)
	stored3, _ := d.repo.GetBoss(ctx, boss3.GetBossId())
	if stored3.Status != repo.BossStatusSettled {
		t.Fatalf("expired boss should be settled by background task: %s", stored3.Status)
	}
}
