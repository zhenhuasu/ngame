package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/social/repo"
	socialstore "ngame/internal/social/store"
	"ngame/internal/testkit"
	"ngame/pkg/config"
)

// TestChatSendValidationAndMute 验证聊天内容校验、敏感词、禁言/封禁/账号异常与频道权限。
func TestChatSendValidationAndMute(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{ChatMaxLength: 20, ChatSensitiveWords: []string{"外挂", "admin"}})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)

	// 内容边界校验
	cases := []struct {
		name string
		req  *socialv1.SendChatMessageRequest
		code codes.Code
	}{
		{"missing player", &socialv1.SendChatMessageRequest{Content: "hi"}, codes.InvalidArgument},
		{"bad channel", &socialv1.SendChatMessageRequest{PlayerId: 1001, Channel: "private", Content: "hi"}, codes.InvalidArgument},
		{"system channel", &socialv1.SendChatMessageRequest{PlayerId: 1001, Channel: "system", Content: "hi"}, codes.PermissionDenied},
		{"empty content", &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "   "}, codes.InvalidArgument},
		{"too long", &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "123456789012345678901"}, codes.InvalidArgument},
		{"control char", &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "hi\x00there"}, codes.InvalidArgument},
		{"sensitive", &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "出售外挂"}, codes.InvalidArgument},
		{"case insensitive sensitive", &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "I am ADMINS"}, codes.InvalidArgument},
	}
	for _, tc := range cases {
		_, err := d.svc.SendChatMessage(ctx, tc.req)
		if status.Code(err) != tc.code {
			t.Fatalf("%s: code=%v want %v (err=%v)", tc.name, status.Code(err), tc.code, err)
		}
	}
	// 客户端伪造的频道名称会被归一化，昵称缺失时回源 player。
	msg, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{
		PlayerId: 1001, Channel: " WORLD ", Content: "  大家好  ",
	})
	if err != nil || msg.GetChannel() != chatChannelWorld || msg.GetContent() != "大家好" ||
		msg.GetSenderName() != "玩家1001" || msg.GetStatus() != repo.ChatStatusVisible || msg.GetId() <= 0 {
		t.Fatalf("send world message unexpected: %+v err=%v", msg, err)
	}

	// 禁言复用 account.mute_until
	d.account.sessions[1001].MuteUntil = d.fixedNow.Add(time.Minute).Unix()
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "禁言中"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("muted send want PermissionDenied, got %v", err)
	}
	// 禁言到期时间等于当前秒视为已解禁
	d.account.sessions[1001].MuteUntil = d.fixedNow.Unix()
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "已解禁"}); err != nil {
		t.Fatalf("unmuted send: %v", err)
	}
	// 封禁账号与不存在的账号
	d.account.sessions[1001].Status = 1
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "封禁"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("banned send want PermissionDenied, got %v", err)
	}
	d.account.sessions[1001].Status = 0
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 9999, Content: "不存在"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing account send want PermissionDenied, got %v", err)
	}
	// account 服务异常时写链路拒绝发送（不能绕过禁言校验）
	d.account.err = status.Error(codes.Unavailable, "account down")
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "降级"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("account down send want Unavailable, got %v", err)
	}
	d.account.err = nil

	// 公会频道：未入会拒绝；入会后使用服务端公会 ID，伪造其他公会 ID 拒绝
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Channel: "guild", Content: "hi"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("non member guild chat want FailedPrecondition, got %v", err)
	}
	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "聊天公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	gmsg, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{
		PlayerId: 1001, Channel: "guild", GuildId: guild.GetId(), Content: "公会消息",
	})
	if err != nil || gmsg.GetGuildId() != guild.GetId() {
		t.Fatalf("guild message unexpected: %+v err=%v", gmsg, err)
	}
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{
		PlayerId: 1001, Channel: "guild", GuildId: guild.GetId() + 1, Content: "越权",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forged guild id want PermissionDenied, got %v", err)
	}
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{
		PlayerId: 1002, Channel: "guild", Content: "非成员",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("other non member guild chat want FailedPrecondition, got %v", err)
	}
}

// TestChatListSinceIDAndCache 验证短轮询 since_id 增量、limit 截断、公会频道隔离与 Redis 缓存/降级。
func TestChatListSinceIDAndCache(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002)
	fr := testkit.NewFakeRedis()
	d.svc.store = socialstore.New(fr)

	m1, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "第一条"})
	if err != nil {
		t.Fatalf("send m1: %v", err)
	}
	m2, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1002, Content: "第二条"})
	if err != nil {
		t.Fatalf("send m2: %v", err)
	}
	// 缓存路径应返回两条可见消息（升序）
	all, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, SinceId: 0})
	if err != nil || len(all.GetMessages()) != 2 || all.GetMessages()[0].GetId() != m1.GetId() || all.GetMessages()[1].GetId() != m2.GetId() {
		t.Fatalf("list all from cache unexpected: %+v err=%v", all, err)
	}
	// since_id 增量只返回更新的消息
	delta, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, SinceId: m1.GetId()})
	if err != nil || len(delta.GetMessages()) != 1 || delta.GetMessages()[0].GetId() != m2.GetId() {
		t.Fatalf("delta list unexpected: %+v err=%v", delta, err)
	}
	// limit=1 截断
	limited, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, Limit: 1})
	if err != nil || len(limited.GetMessages()) != 1 || limited.GetMessages()[0].GetId() != m1.GetId() {
		t.Fatalf("limited list unexpected: %+v err=%v", limited, err)
	}
	// Redis 异常时缓存读取降级，回退数据库仍能返回消息
	fr.Err = status.Error(codes.Unavailable, "redis down")
	fallback, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, SinceId: m1.GetId()})
	if err != nil || len(fallback.GetMessages()) != 1 || fallback.GetMessages()[0].GetId() != m2.GetId() {
		t.Fatalf("db fallback list unexpected: %+v err=%v", fallback, err)
	}
	fr.Err = nil

	// 公会频道隔离：非成员无法拉取
	if _, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, Channel: "guild"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("non member list guild want FailedPrecondition, got %v", err)
	}
	guild, err := d.svc.CreateGuild(ctx, &socialv1.CreateGuildRequest{PlayerId: 1001, Name: "列表公会"})
	if err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{
		PlayerId: 1001, Channel: "guild", Content: "公会消息",
	}); err != nil {
		t.Fatalf("send guild msg: %v", err)
	}
	glist, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, Channel: "guild"})
	if err != nil || len(glist.GetMessages()) != 1 || glist.GetMessages()[0].GetGuildId() != guild.GetId() {
		t.Fatalf("guild list unexpected: %+v err=%v", glist, err)
	}
	// 系统频道广场无需公会归属即可读取
	sys, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{Content: "系统公告"})
	if err != nil {
		t.Fatalf("send system message: %v", err)
	}
	slist, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1002, Channel: "system"})
	if err != nil || len(slist.GetMessages()) != 1 || slist.GetMessages()[0].GetId() != sys.GetId() {
		t.Fatalf("system list unexpected: %+v err=%v", slist, err)
	}
}

// TestChatRateLimitAndDegrade 验证 Redis 频率限流生效，Redis 故障时限流降级放行不阻断聊天。
func TestChatRateLimitAndDegrade(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{ChatRateLimitPerMinute: 2})
	ctx := context.Background()
	d.seedPlayer(1001)
	fr := testkit.NewFakeRedis()
	d.svc.store = socialstore.New(fr)

	for i := 0; i < 2; i++ {
		if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "消息"}); err != nil {
			t.Fatalf("send #%d: %v", i, err)
		}
	}
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "超限"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("third send want ResourceExhausted, got %v", err)
	}
	// Redis 故障时降级放行：仍可落库发送
	fr.Err = status.Error(codes.Unavailable, "redis down")
	if _, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "降级消息"}); err != nil {
		t.Fatalf("send with redis down should degrade and succeed: %v", err)
	}
}

// TestChatReportAndAdminGovernance 验证举报幂等、管理端二次鉴权、删除/处理举报、审计与敏感内容保护。
func TestChatReportAndAdminGovernance(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002)
	d.admin.perms[5001] = map[string]bool{"social:read": true, "social:write": true}
	d.admin.perms[5002] = map[string]bool{"social:read": true}

	msg, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "被举报内容"})
	if err != nil {
		t.Fatalf("send msg: %v", err)
	}
	// 举报：参数校验与幂等
	if _, err := d.svc.ReportChatMessage(ctx, &socialv1.ReportChatMessageRequest{PlayerId: 1002, MessageId: msg.GetId()}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty reason want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.ReportChatMessage(ctx, &socialv1.ReportChatMessageRequest{PlayerId: 1002, MessageId: 99999, Reason: "违规"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing message want NotFound, got %v", err)
	}
	report, err := d.svc.ReportChatMessage(ctx, &socialv1.ReportChatMessageRequest{PlayerId: 1002, MessageId: msg.GetId(), Reason: "违规"})
	if err != nil || report.GetStatus() != repo.ChatReportOpen {
		t.Fatalf("report unexpected: %+v err=%v", report, err)
	}
	dupReport, err := d.svc.ReportChatMessage(ctx, &socialv1.ReportChatMessageRequest{PlayerId: 1002, MessageId: msg.GetId(), Reason: "重复"})
	if err != nil || dupReport.GetId() != report.GetId() {
		t.Fatalf("repeat report unexpected: %+v err=%v", dupReport, err)
	}
	// 举报落审计（operator_id=0 的玩家行为）
	foundReportAudit := false
	for _, a := range d.admin.audits {
		if a.GetAction() == "social.chat.report" && a.GetTargetId() == msg.GetId() {
			foundReportAudit = true
		}
	}
	if !foundReportAudit {
		t.Fatalf("report audit not recorded: %+v", d.admin.audits)
	}

	// 写操作无 social:write 被服务端二次鉴权拒绝
	if _, err := d.svc.AdminDeleteChatMessage(ctx, &socialv1.AdminDeleteChatMessageRequest{
		MessageId: msg.GetId(), Reason: "违规", OperatorId: 5002, Operator: "reader",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delete without write perm want PermissionDenied, got %v", err)
	}
	// 管理员删除消息：软删除、幂等、写审计并带真实操作人
	deleted, err := d.svc.AdminDeleteChatMessage(ctx, &socialv1.AdminDeleteChatMessageRequest{
		MessageId: msg.GetId(), Reason: "违规", OperatorId: 5001, Operator: "admin1", RequestId: "req-1",
	})
	if err != nil || deleted.GetStatus() != repo.ChatStatusDeleted {
		t.Fatalf("delete message unexpected: %+v err=%v", deleted, err)
	}
	again, err := d.svc.AdminDeleteChatMessage(ctx, &socialv1.AdminDeleteChatMessageRequest{
		MessageId: msg.GetId(), Reason: "违规", OperatorId: 5001, Operator: "admin1", RequestId: "req-2",
	})
	if err != nil || again.GetStatus() != repo.ChatStatusDeleted {
		t.Fatalf("repeat delete should be idempotent: %+v err=%v", again, err)
	}
	// 删除后普通拉取不可见
	list, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1002})
	if err != nil || len(list.GetMessages()) != 0 {
		t.Fatalf("deleted message should be hidden: %+v err=%v", list, err)
	}

	// 举报列表：读权限与状态过滤校验
	if _, err := d.svc.AdminListChatReports(ctx, &socialv1.AdminListChatReportsRequest{Status: "bad", OperatorId: 5001, Operator: "admin1"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad report status want InvalidArgument, got %v", err)
	}
	reports, err := d.svc.AdminListChatReports(ctx, &socialv1.AdminListChatReportsRequest{
		Status: repo.ChatReportOpen, OperatorId: 5002, Operator: "reader",
	})
	if err != nil || len(reports.GetReports()) != 1 || reports.GetReports()[0].GetId() != report.GetId() {
		t.Fatalf("list reports unexpected: %+v err=%v", reports, err)
	}

	// 处理举报（dismiss）：重复同动作幂等，不同动作冲突
	if _, err := d.svc.AdminResolveChatReport(ctx, &socialv1.AdminResolveChatReportRequest{
		ReportId: report.GetId(), Action: "bad", OperatorId: 5001, Operator: "admin1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad resolve action want InvalidArgument, got %v", err)
	}
	resolved, err := d.svc.AdminResolveChatReport(ctx, &socialv1.AdminResolveChatReportRequest{
		ReportId: report.GetId(), Action: "dismiss", Remark: "无违规", OperatorId: 5001, Operator: "admin1", RequestId: "req-3",
	})
	if err != nil || resolved.GetStatus() != repo.ChatReportDismiss || resolved.GetHandler() != "admin1" {
		t.Fatalf("resolve dismiss unexpected: %+v err=%v", resolved, err)
	}
	if again, err := d.svc.AdminResolveChatReport(ctx, &socialv1.AdminResolveChatReportRequest{
		ReportId: report.GetId(), Action: "dismiss", OperatorId: 5001, Operator: "admin1",
	}); err != nil || again.GetStatus() != repo.ChatReportDismiss {
		t.Fatalf("repeat dismiss unexpected: %+v err=%v", again, err)
	}
	if _, err := d.svc.AdminResolveChatReport(ctx, &socialv1.AdminResolveChatReportRequest{
		ReportId: report.GetId(), Action: "delete", OperatorId: 5001, Operator: "admin1",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("conflicting resolve want FailedPrecondition, got %v", err)
	}

	// 处理中删除动作会联动软删除消息
	msg2, _ := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "第二条被举报"})
	report2, _ := d.svc.ReportChatMessage(ctx, &socialv1.ReportChatMessageRequest{PlayerId: 1002, MessageId: msg2.GetId(), Reason: "违规"})
	resolved2, err := d.svc.AdminResolveChatReport(ctx, &socialv1.AdminResolveChatReportRequest{
		ReportId: report2.GetId(), Action: "delete", Remark: "确认违规", OperatorId: 5001, Operator: "admin1",
	})
	if err != nil || resolved2.GetStatus() != repo.ChatReportDeleted {
		t.Fatalf("resolve delete unexpected: %+v err=%v", resolved2, err)
	}
	stored2, _ := d.repo.GetChatMessage(ctx, msg2.GetId())
	if stored2 == nil || stored2.Status != repo.ChatStatusDeleted {
		t.Fatalf("report delete should hide message: %+v", stored2)
	}

	// 系统消息：写权限二次鉴权、敏感词校验与审计参数脱敏（只记录长度）
	if _, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{
		Content: "系统维护", OperatorId: 5002, Operator: "reader",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("system message without perm want PermissionDenied, got %v", err)
	}
	if _, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{
		Content: "系统外挂", OperatorId: 5001, Operator: "admin1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("sensitive system message want InvalidArgument, got %v", err)
	}
	sys, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{
		Content: "系统维护通知", OperatorId: 5001, Operator: "admin1", RequestId: "req-4",
	})
	if err != nil || sys.GetChannel() != chatChannelSystem || sys.GetSenderId() != 0 {
		t.Fatalf("system message unexpected: %+v err=%v", sys, err)
	}

	// 审计包含真实操作人、operator_id 与请求 ID，并且不记录消息原文
	var resolveAudit *fakeAudit
	for _, a := range d.admin.audits {
		if a.GetAction() == "social.chat_report.resolve" && a.GetTargetId() == report2.GetId() {
			resolveAudit = &fakeAudit{action: a.GetAction(), operator: a.GetOperator(), operatorID: a.GetOperatorId(), requestID: a.GetRequestId(), params: a.GetParamsJson()}
		}
	}
	if resolveAudit == nil || resolveAudit.operator != "admin1" || resolveAudit.operatorID != 5001 {
		t.Fatalf("resolve audit missing real operator: %+v", resolveAudit)
	}
	foundSystemAudit := false
	for _, a := range d.admin.audits {
		if a.GetAction() == "social.system_message.send" {
			foundSystemAudit = true
			if a.GetOperatorId() != 5001 || a.GetOperator() != "admin1" || a.GetRequestId() != "req-4" {
				t.Fatalf("system audit identity unexpected: %+v", a)
			}
			if strings.Contains(a.GetParamsJson(), "系统维护通知") {
				t.Fatalf("audit must not contain raw message content: %s", a.GetParamsJson())
			}
		}
	}
	if !foundSystemAudit {
		t.Fatalf("system message audit not recorded")
	}

	// admin 服务不可用时写操作二次鉴权失败应快速拒绝，不产生业务副作用
	d.admin.authErr = status.Error(codes.Unavailable, "admin down")
	if _, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{
		Content: "维护", OperatorId: 5001, Operator: "admin1",
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("admin down authorize want Unavailable, got %v", err)
	}
	// 静态 token（operator_id=0）不查询 admin 鉴权，直接放行
	if _, err := d.svc.AdminSendSystemMessage(ctx, &socialv1.AdminSendSystemMessageRequest{
		Content: "静态令牌公告", OperatorId: 0, Operator: "admin_token",
	}); err != nil {
		t.Fatalf("static token system message: %v", err)
	}
}

// fakeAudit 是审计断言用的轻量结构，避免在测试内反复展开 proto 字段。
type fakeAudit struct {
	action     string
	operator   string
	operatorID int64
	requestID  string
	params     string
}

// TestChatCacheGapFallsBackToDB 验证缓存被裁剪后 since_id 早于缓存最早消息时回查数据库补齐遗漏区间。
func TestChatCacheGapFallsBackToDB(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001)
	fr := testkit.NewFakeRedis()
	d.svc.store = socialstore.New(fr)
	m1, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "一"})
	if err != nil {
		t.Fatalf("send m1: %v", err)
	}
	m2, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "二"})
	if err != nil {
		t.Fatalf("send m2: %v", err)
	}
	m3, err := d.svc.SendChatMessage(ctx, &socialv1.SendChatMessageRequest{PlayerId: 1001, Content: "三"})
	if err != nil {
		t.Fatalf("send m3: %v", err)
	}
	// 模拟缓存只保留最新一条消息（LTRIM/淘汰后最早消息丢失）
	key := socialstore.ChatRecentKey(chatChannelWorld, 0)
	fr.Mu.Lock()
	fr.Lists[key] = append([]string(nil), fr.Lists[key][2:]...)
	fr.Mu.Unlock()
	// since_id=0 必须回查 DB 返回完整历史（含已被缓存裁剪的 m1）
	all, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, SinceId: 0})
	if err != nil || len(all.GetMessages()) != 3 || all.GetMessages()[0].GetId() != m1.GetId() || all.GetMessages()[2].GetId() != m3.GetId() {
		t.Fatalf("since=0 should fallback DB and return m1..m3: %+v err=%v", all.GetMessages(), err)
	}
	// since_id 早于缓存最早消息（m1 < m3-1）时必须回查 DB 补齐 m2，而非直接返回仅含 m3 的缓存
	delta, err := d.svc.ListChatMessages(ctx, &socialv1.ListChatMessagesRequest{PlayerId: 1001, SinceId: m1.GetId()})
	if err != nil || len(delta.GetMessages()) != 2 || delta.GetMessages()[0].GetId() != m2.GetId() || delta.GetMessages()[1].GetId() != m3.GetId() {
		t.Fatalf("gap since should fallback DB and return m2,m3: %+v err=%v", delta.GetMessages(), err)
	}
}
