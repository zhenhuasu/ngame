package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/social/repo"
	"ngame/pkg/config"
)

// TestGuildLifecycleOpenAndApproval 覆盖公会创建校验、open/approval 加入流程、角色管理、踢人、转让与退出。
func TestGuildLifecycleOpenAndApproval(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)

	// 名称与参数校验
	for _, tc := range []struct {
		name     string
		playerID int64
		guild    string
		joinType string
	}{
		{"short name", 1001, "a", ""},
		{"sensitive name", 1001, "官方外挂", ""},
		{"bad join type", 1001, "正常公会", "invite"},
		{"missing player", 0, "正常公会", ""},
	} {
		if _, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{
			PlayerId: tc.playerID, Name: tc.guild, JoinType: tc.joinType,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: want InvalidArgument, got %v", tc.name, err)
		}
	}

	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{
		PlayerId: 1001, Name: "测试公会", Notice: "欢迎", JoinType: "open",
	})
	if err != nil || guild.GetId() <= 0 || guild.GetLeaderId() != 1001 || guild.GetMemberCount() != 1 || guild.GetLevel() != 1 {
		t.Fatalf("create guild unexpected: %+v err=%v", guild, err)
	}
	if _, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "另一个公会"}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("already in guild want AlreadyExists, got %v", err)
	}
	if _, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1002, Name: "测试公会"}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate name want AlreadyExists, got %v", err)
	}

	list, err := d.svc.ListGuilds(ctx, &socialv1.ListGuildsRequest{Keyword: "测试"})
	if err != nil || len(list.GetGuilds()) != 1 || list.GetGuilds()[0].GetId() != guild.GetId() {
		t.Fatalf("list guilds unexpected: %+v err=%v", list, err)
	}
	detail, err := d.svc.GetMyGuild(ctx, &socialv1.GetMyGuildRequest{PlayerId: 1001})
	if err != nil || detail.GetMyRole() != guildRoleLeader || len(detail.GetMembers()) != 1 || detail.GetGuild().GetId() != guild.GetId() {
		t.Fatalf("my guild unexpected: %+v err=%v", detail, err)
	}
	if _, err := d.svc.GetMyGuild(ctx, &socialv1.GetMyGuildRequest{PlayerId: 1002}); status.Code(err) != codes.NotFound {
		t.Fatalf("non member get guild want NotFound, got %v", err)
	}

	// open 公会直接加入
	app, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild.GetId()})
	if err != nil || app.GetStatus() != repo.ApplicationApproved {
		t.Fatalf("join open guild unexpected: %+v err=%v", app, err)
	}
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild.GetId()}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("rejoin guild want AlreadyExists, got %v", err)
	}
	// 普通成员无权查看申请列表与调整角色
	if _, err := d.svc.ListGuildApplications(ctx, &socialv1.ListGuildApplicationsRequest{PlayerId: 1002}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member list apps want PermissionDenied, got %v", err)
	}
	if _, err := d.svc.SetGuildMemberRole(ctx, &socialv1.SetGuildMemberRoleRequest{
		PlayerId: 1002, TargetPlayerId: 1001, Role: guildRoleOfficer,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member set role want PermissionDenied, got %v", err)
	}
	// 会长设置官员
	member, err := d.svc.SetGuildMemberRole(ctx, &socialv1.SetGuildMemberRoleRequest{
		PlayerId: 1001, TargetPlayerId: 1002, Role: guildRoleOfficer,
	})
	if err != nil || member.GetRole() != guildRoleOfficer {
		t.Fatalf("set officer unexpected: %+v err=%v", member, err)
	}
	// 非法角色/修改自己
	if _, err := d.svc.SetGuildMemberRole(ctx, &socialv1.SetGuildMemberRoleRequest{
		PlayerId: 1001, TargetPlayerId: 1002, Role: guildRoleLeader,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad role want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.SetGuildMemberRole(ctx, &socialv1.SetGuildMemberRoleRequest{
		PlayerId: 1001, TargetPlayerId: 1001, Role: guildRoleOfficer,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("set own role want InvalidArgument, got %v", err)
	}

	// 官员可修改公告并切换为审批加入
	updated, err := d.svc.UpdateGuild(ctx, &socialv1.UpdateGuildRequest{
		PlayerId: 1002, Notice: "新公告", JoinType: "approval",
	})
	if err != nil || updated.GetJoinType() != guildJoinApproval || updated.GetNotice() != "新公告" {
		t.Fatalf("update guild unexpected: %+v err=%v", updated, err)
	}

	// approval 公会：申请 -> 重复申请幂等 -> 官员审批通过
	app3, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1003, GuildId: guild.GetId(), Message: "求加入"})
	if err != nil || app3.GetStatus() != repo.ApplicationPending {
		t.Fatalf("apply approval guild unexpected: %+v err=%v", app3, err)
	}
	dup3, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1003, GuildId: guild.GetId()})
	if err != nil || dup3.GetId() != app3.GetId() || dup3.GetStatus() != repo.ApplicationPending {
		t.Fatalf("duplicate apply unexpected: %+v err=%v", dup3, err)
	}
	apps, err := d.svc.ListGuildApplications(ctx, &socialv1.ListGuildApplicationsRequest{PlayerId: 1002})
	if err != nil || len(apps.GetApplications()) != 1 || apps.GetApplications()[0].GetPlayerId() != 1003 {
		t.Fatalf("list applications unexpected: %+v err=%v", apps, err)
	}
	approved, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1002, ApplicationId: app3.GetId(), Accept: true,
	})
	if err != nil || approved.GetStatus() != repo.ApplicationApproved {
		t.Fatalf("approve unexpected: %+v err=%v", approved, err)
	}
	// 重复审批幂等
	if again, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1002, ApplicationId: app3.GetId(), Accept: true,
	}); err != nil || again.GetStatus() != repo.ApplicationApproved {
		t.Fatalf("repeat approve unexpected: %+v err=%v", again, err)
	}
	detail, _ = d.svc.GetMyGuild(ctx, &socialv1.GetMyGuildRequest{PlayerId: 1001})
	if detail.GetGuild().GetMemberCount() != 3 || len(detail.GetMembers()) != 3 {
		t.Fatalf("member count should be 3: %+v", detail)
	}

	// 官员不能踢会长；会长可踢官员
	if _, err := d.svc.KickGuildMember(ctx, &socialv1.KickGuildMemberRequest{
		PlayerId: 1002, TargetPlayerId: 1001,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("officer kick leader want PermissionDenied, got %v", err)
	}
	if _, err := d.svc.KickGuildMember(ctx, &socialv1.KickGuildMemberRequest{
		PlayerId: 1001, TargetPlayerId: 1002,
	}); err != nil {
		t.Fatalf("leader kick officer: %v", err)
	}
	// 踢不在公会成员幂等成功
	if _, err := d.svc.KickGuildMember(ctx, &socialv1.KickGuildMemberRequest{
		PlayerId: 1001, TargetPlayerId: 1002,
	}); err != nil {
		t.Fatalf("kick absent member should be idempotent: %v", err)
	}
	// 转让会长
	if _, err := d.svc.TransferGuildLeader(ctx, &socialv1.TransferGuildLeaderRequest{
		PlayerId: 1001, TargetPlayerId: 1003,
	}); err != nil {
		t.Fatalf("transfer leader: %v", err)
	}
	if _, err := d.svc.TransferGuildLeader(ctx, &socialv1.TransferGuildLeaderRequest{
		PlayerId: 1001, TargetPlayerId: 1003,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non leader transfer want PermissionDenied, got %v", err)
	}
	detail, _ = d.svc.GetMyGuild(ctx, &socialv1.GetMyGuildRequest{PlayerId: 1003})
	if detail.GetMyRole() != guildRoleLeader {
		t.Fatalf("new leader role = %s", detail.GetMyRole())
	}
	// 普通成员退出；未加入者退出幂等成功
	if _, err := d.svc.LeaveGuild(ctx, &socialv1.LeaveGuildRequest{PlayerId: 1001}); err != nil {
		t.Fatalf("leave guild: %v", err)
	}
	if resp, err := d.svc.LeaveGuild(ctx, &socialv1.LeaveGuildRequest{PlayerId: 1001}); err != nil || !resp.GetOk() {
		t.Fatalf("repeat leave should be idempotent: reply=%+v err=%v", resp, err)
	}
	// 只剩会长一人时退出自动解散
	if _, err := d.svc.LeaveGuild(ctx, &socialv1.LeaveGuildRequest{PlayerId: 1003}); err != nil {
		t.Fatalf("leader leave alone should disband: %v", err)
	}
	if _, err := d.svc.GetMyGuild(ctx, &socialv1.GetMyGuildRequest{PlayerId: 1003}); status.Code(err) != codes.NotFound {
		t.Fatalf("disbanded guild should be NotFound, got %v", err)
	}
}

// TestGuildApprovalRejectAndDisband 验证审批拒绝、重复拒绝幂等、已拒绝不可通过及会长解散。
func TestGuildApprovalRejectAndDisband(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{GuildMaxMembers: 2})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)

	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{
		PlayerId: 1001, Name: "审批公会", JoinType: "approval",
	})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	// 拒绝申请后可重新申请
	app2, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild.GetId()})
	if err != nil {
		t.Fatalf("apply 1002: %v", err)
	}
	rejected, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1001, ApplicationId: app2.GetId(), Accept: false,
	})
	if err != nil || rejected.GetStatus() != repo.ApplicationRejected {
		t.Fatalf("reject unexpected: %+v err=%v", rejected, err)
	}
	if again, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1001, ApplicationId: app2.GetId(), Accept: false,
	}); err != nil || again.GetStatus() != repo.ApplicationRejected {
		t.Fatalf("repeat reject unexpected: %+v err=%v", again, err)
	}
	if _, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1001, ApplicationId: app2.GetId(), Accept: true,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("accept rejected want FailedPrecondition, got %v", err)
	}
	// 重新申请重置 pending 并通过，占满 2 人上限
	app2b, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild.GetId()})
	if err != nil || app2b.GetStatus() != repo.ApplicationPending || app2b.GetId() != app2.GetId() {
		t.Fatalf("reapply unexpected: %+v err=%v", app2b, err)
	}
	if _, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1001, ApplicationId: app2b.GetId(), Accept: true,
	}); err != nil {
		t.Fatalf("approve 1002: %v", err)
	}
	// 第三名玩家审批通过时公会已满
	app3, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1003, GuildId: guild.GetId()})
	if err != nil {
		t.Fatalf("apply 1003: %v", err)
	}
	if _, err := d.svc.RespondGuildApplication(ctx, &socialv1.RespondGuildApplicationRequest{
		PlayerId: 1001, ApplicationId: app3.GetId(), Accept: true,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("approve over capacity want FailedPrecondition, got %v", err)
	}
	// 普通成员不能解散；会长解散后重复解散幂等
	if _, err := d.svc.DisbandGuild(ctx, &socialv1.DisbandGuildRequest{PlayerId: 1002}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member disband want PermissionDenied, got %v", err)
	}
	if res, err := d.svc.DisbandGuild(ctx, &socialv1.DisbandGuildRequest{PlayerId: 1001}); err != nil || !res.GetOk() {
		t.Fatalf("disband: reply=%+v err=%v", res, err)
	}
	if res, err := d.svc.DisbandGuild(ctx, &socialv1.DisbandGuildRequest{PlayerId: 1001}); err != nil || !res.GetOk() {
		t.Fatalf("repeat disband should be idempotent: reply=%+v err=%v", res, err)
	}
	// 会长有其他成员时不能直接退出
	guild2, _ := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "新公会", JoinType: "open"})
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild2.GetId()}); err != nil {
		t.Fatalf("join new guild: %v", err)
	}
	if _, err := d.svc.LeaveGuild(ctx, &socialv1.LeaveGuildRequest{PlayerId: 1001}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("leader leave with members want FailedPrecondition, got %v", err)
	}
}

// TestGuildDonateIdempotentAndRetry 验证每日捐献幂等扣款、贡献/经验累加、余额不足失败重试与并发状态保护。
func TestGuildDonateIdempotentAndRetry(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{
		GuildDonateGold: 1000, GuildDonateExp: 100, GuildDonateContribution: 100, GuildExpPerLevel: 150,
	})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)
	d.wallet.setBalance(1001, "gold", 5000)
	d.wallet.setBalance(1002, "gold", 5000)
	d.wallet.setBalance(1003, "gold", 500)

	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "捐献公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}

	reply, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1001})
	if err != nil || reply.GetDuplicate() || reply.GetGold() != 1000 || reply.GetExpGain() != 100 ||
		reply.GetContribution() != 100 || reply.GetGuildExp() != 100 || reply.GetGuildLevel() != 1 || reply.GetGoldBalance() != 4000 {
		t.Fatalf("first donate unexpected: %+v err=%v", reply, err)
	}
	if len(d.wallet.debits) != 1 {
		t.Fatalf("wallet debit calls = %d, want 1", len(d.wallet.debits))
	}
	debit := d.wallet.debits[0]
	if debit.GetPlayerId() != 1001 || debit.GetAmount() != 1000 || debit.GetCurrency() != "gold" ||
		debit.GetBizType() != guildDonateBizType || debit.GetBizId() != "guild_donate:1001:20261229" {
		t.Fatalf("wallet debit request unexpected: %+v", debit)
	}
	// 重复捐献幂等：不重复扣款、不重复累加贡献/经验
	dup, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1001})
	if err != nil || !dup.GetDuplicate() || dup.GetContribution() != 100 || dup.GetGuildExp() != 100 || dup.GetGoldBalance() != 4000 {
		t.Fatalf("duplicate donate unexpected: %+v err=%v", dup, err)
	}
	if len(d.wallet.debits) != 1 {
		t.Fatalf("duplicate donate should not call wallet again: calls=%d", len(d.wallet.debits))
	}

	// 第二名成员捐献后公会升到 2 级（200/150 + 1）
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1002, GuildId: guild.GetId()}); err != nil {
		t.Fatalf("join guild: %v", err)
	}
	reply2, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1002})
	if err != nil || reply2.GetDuplicate() || reply2.GetContribution() != 100 || reply2.GetGuildExp() != 200 || reply2.GetGuildLevel() != 2 {
		t.Fatalf("second member donate unexpected: %+v err=%v", reply2, err)
	}

	// 余额不足：标记 failed 返回 FailedPrecondition，充值后当日重试成功
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1003, GuildId: guild.GetId()}); err != nil {
		t.Fatalf("join guild 1003: %v", err)
	}
	if _, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1003}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("insufficient gold want FailedPrecondition, got %v", err)
	}
	row, err := d.repo.GetGuildDonationByDate(ctx, 1003, "20261229")
	if err != nil || row == nil || row.Status != repo.DonationFailed {
		t.Fatalf("failed donation row unexpected: %+v err=%v", row, err)
	}
	d.wallet.setBalance(1003, "gold", 2000)
	retry, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1003})
	if err != nil || retry.GetDuplicate() || retry.GetContribution() != 100 || retry.GetGuildExp() != 300 || retry.GetGoldBalance() != 1000 {
		t.Fatalf("retry donate unexpected: %+v err=%v", retry, err)
	}

	// wallet 临时故障同样标记 failed 并允许重试，不重复累加
	d.seedPlayer(1004)
	if _, err := d.svc.ApplyGuild(ctx, &socialv1.ApplyGuildRequest{PlayerId: 1004, GuildId: guild.GetId()}); err != nil {
		t.Fatalf("join guild 1004: %v", err)
	}
	d.wallet.setBalance(1004, "gold", 5000)
	d.wallet.debitErr = status.Error(codes.Unavailable, "wallet down")
	if _, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1004}); status.Code(err) != codes.Unavailable {
		t.Fatalf("wallet down want Unavailable, got %v", err)
	}
	d.wallet.debitErr = nil
	if reply4, err := d.svc.DonateGuild(ctx, &socialv1.DonateGuildRequest{PlayerId: 1004}); err != nil || reply4.GetDuplicate() || reply4.GetGuildExp() != 400 {
		t.Fatalf("retry after wallet error unexpected: %+v err=%v", reply4, err)
	}

	// 直接验证仓储层 CompleteGuildDonation 的并发/重试保护：已 paid 的捐献再次 complete 返回 applied=false 且不重复累加。
	paidRow, err := d.repo.GetGuildDonationByDate(ctx, 1001, "20261229")
	if err != nil || paidRow == nil {
		t.Fatalf("load paid donation: %+v err=%v", paidRow, err)
	}
	memberBefore, err := d.repo.GetGuildMember(ctx, 1001)
	if err != nil || memberBefore == nil {
		t.Fatalf("load member: %+v err=%v", memberBefore, err)
	}
	guildBefore, err := d.repo.GetGuild(ctx, guild.GetId())
	if err != nil || guildBefore == nil {
		t.Fatalf("load guild: %+v err=%v", guildBefore, err)
	}
	_, exp, contribution, applied, err := d.repo.CompleteGuildDonation(ctx, paidRow, 150)
	if err != nil || applied {
		t.Fatalf("re-complete paid donation should not apply: applied=%v err=%v", applied, err)
	}
	if contribution != memberBefore.Contribution || exp != guildBefore.Exp {
		t.Fatalf("paid donation double counted: contribution=%d/%d exp=%d/%d",
			contribution, memberBefore.Contribution, exp, guildBefore.Exp)
	}
}
