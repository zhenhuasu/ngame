package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/pkg/config"
)

// TestResolveAssistValidationAndRelation 验证助战参数、配置校验、配置/依赖降级、好友/公会关系与配置上限截断。
func TestResolveAssistValidationAndRelation(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{AssistDefaultDailyLimit: 3})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)

	// 参数与自身借用
	if _, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 0, OwnerPlayerId: 1002, StageId: 1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing player want InvalidArgument, got %v", err)
	}
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1001, StageId: 1}); err != nil || reply.GetAllowed() || reply.GetReason() == "" {
		t.Fatalf("self assist should be rejected: %+v err=%v", reply, err)
	}
	// config 服务不可用/异常
	savedConfig := d.svc.configCli
	d.svc.configCli = nil
	if _, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); status.Code(err) != codes.Unavailable {
		t.Fatalf("nil config client want Unavailable, got %v", err)
	}
	d.svc.configCli = savedConfig
	d.configCli.err = status.Error(codes.Unavailable, "config down")
	if _, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); status.Code(err) != codes.Unavailable {
		t.Fatalf("config error want Unavailable, got %v", err)
	}
	d.configCli.err = nil
	// 开关关闭 / 关卡不在白名单
	d.configCli.assist = &configv1.AssistConfigInfo{Enabled: false, AllowedStageIds: []int32{1}}
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || reply.GetAllowed() || reply.GetReason() != "assist disabled" {
		t.Fatalf("disabled assist unexpected: %+v err=%v", reply, err)
	}
	d.configCli.assist = &configv1.AssistConfigInfo{Enabled: true, AllowedStageIds: []int32{1}, AllowedTowerIds: []int32{1}, MaxTowerLevel: 5, DailyLimit: 2}
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 2}); err != nil || reply.GetAllowed() || reply.GetReason() != "stage not allowed for assist" {
		t.Fatalf("stage not allowed unexpected: %+v err=%v", reply, err)
	}
	// 非好友/非同公会拒绝
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || reply.GetAllowed() || reply.GetReason() != "not friend or guild member" {
		t.Fatalf("stranger assist unexpected: %+v err=%v", reply, err)
	}

	// 好友关系：塔等级只保留白名单塔，并截断到 max_tower_level
	makeFriends(t, d, 1001, 1002)
	d.inventory.towers[1002] = []*inventoryv1.TowerInfo{
		{TowerId: 1, Level: 8}, {TowerId: 2, Level: 3}, {TowerId: 0, Level: 4},
	}
	reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1})
	if err != nil || !reply.GetAllowed() || reply.GetSource() != "friend" || reply.GetOwnerPlayerId() != 1002 {
		t.Fatalf("friend assist unexpected: %+v err=%v", reply, err)
	}
	if len(reply.GetTowerLevels()) != 1 || reply.GetTowerLevels()[1] != 5 {
		t.Fatalf("assist tower levels should be truncated/filtered: %+v", reply.GetTowerLevels())
	}
	// 第二次仍允许，第三次触发每日助战上限
	if r2, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || !r2.GetAllowed() {
		t.Fatalf("second assist unexpected: %+v err=%v", r2, err)
	}
	if r3, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || r3.GetAllowed() || r3.GetReason() != "daily assist limit reached" {
		t.Fatalf("third assist should hit daily limit: %+v err=%v", r3, err)
	}
	// 开局失败归还一次后恢复可用
	d.svc.ReleaseAssistUsage(ctx, 1001)
	if r4, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || !r4.GetAllowed() {
		t.Fatalf("assist after release unexpected: %+v err=%v", r4, err)
	}

	// 公会关系：即使不是好友也能借用，source=guild
	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1002, Name: "助战公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1003, GuildId: guild.GetId()}); err != nil {
		t.Fatalf("join guild: %v", err)
	}
	d.inventory.towers[1002] = []*inventoryv1.TowerInfo{{TowerId: 1, Level: 2}}
	// 1003 使用今日首次助战额度（测试用户 1001 已用尽，故切到 1003）
	guildReply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1003, OwnerPlayerId: 1002, StageId: 1})
	if err != nil || !guildReply.GetAllowed() || guildReply.GetSource() != "guild" || guildReply.GetTowerLevels()[1] != 2 {
		t.Fatalf("guild assist unexpected: %+v err=%v", guildReply, err)
	}

	// 目标玩家不存在拒绝
	d.player.profiles[1002] = nil
	delete(d.player.profiles, 1002)
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || reply.GetAllowed() || reply.GetReason() != "owner not found" {
		t.Fatalf("missing owner unexpected: %+v err=%v", reply, err)
	}
}

// TestResolveAssistDependencyDegrade 验证 inventory 异常返回 Unavailable（供 battle 按无加成降级）与无可借用塔拒绝。
func TestResolveAssistDependencyDegrade(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002)
	makeFriends(t, d, 1001, 1002)
	d.configCli.assist = &configv1.AssistConfigInfo{Enabled: true, AllowedStageIds: []int32{1}, DailyLimit: 3}

	// 无可借用塔（owner 没有塔）
	if reply, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); err != nil || reply.GetAllowed() || reply.GetReason() != "no assist towers available" {
		t.Fatalf("no towers unexpected: %+v err=%v", reply, err)
	}
	// inventory 异常时返回 Unavailable，由 battle 降级为无加成
	d.inventory.getErr = status.Error(codes.Unavailable, "inventory down")
	if _, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); status.Code(err) != codes.Unavailable {
		t.Fatalf("inventory down want Unavailable, got %v", err)
	}
	// player 异常时返回 Unavailable
	d.inventory.getErr = nil
	d.inventory.towers[1002] = []*inventoryv1.TowerInfo{{TowerId: 1, Level: 2}}
	d.player.getErr = status.Error(codes.Unavailable, "player down")
	if _, err := d.svc.ResolveAssist(ctx, &socialv1.ResolveAssistRequest{PlayerId: 1001, OwnerPlayerId: 1002, StageId: 1}); status.Code(err) != codes.Unavailable {
		t.Fatalf("player down want Unavailable, got %v", err)
	}
}
