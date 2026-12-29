package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
)

// fakeWalletClient 记录 Credit 请求，用于断言 GM 发奖透传的金额、币种与幂等键。
type fakeWalletClient struct {
	walletv1.WalletClient
	credits []*walletv1.CreditRequest
	err     error
}

func (f *fakeWalletClient) Credit(_ context.Context, req *walletv1.CreditRequest, _ ...grpc.CallOption) (*walletv1.BalanceReply, error) {
	f.credits = append(f.credits, req)
	if f.err != nil {
		return nil, f.err
	}
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Currency: req.GetCurrency(), Balance: 100}, nil
}

// fakePlayerClient 记录 AddReward 请求。
type fakePlayerClient struct {
	playerv1.PlayerClient
	rewards []*playerv1.AddRewardRequest
	err     error
}

func (f *fakePlayerClient) AddReward(_ context.Context, req *playerv1.AddRewardRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.rewards = append(f.rewards, req)
	if f.err != nil {
		return nil, f.err
	}
	return &playerv1.PlayerProfile{PlayerId: req.GetPlayerId()}, nil
}

// fakeInventoryClient 记录 AddItem 请求。
type fakeInventoryClient struct {
	inventoryv1.InventoryClient
	adds []*inventoryv1.AddItemRequest
	err  error
}

func (f *fakeInventoryClient) AddItem(_ context.Context, req *inventoryv1.AddItemRequest, _ ...grpc.CallOption) (*inventoryv1.AddItemReply, error) {
	f.adds = append(f.adds, req)
	if f.err != nil {
		return nil, f.err
	}
	return &inventoryv1.AddItemReply{Ok: true}, nil
}

// fakeMailClient 记录 SendMail 请求。
type fakeMailClient struct {
	mailv1.MailClient
	sent []*mailv1.SendMailRequest
	err  error
}

func (f *fakeMailClient) SendMail(_ context.Context, req *mailv1.SendMailRequest, _ ...grpc.CallOption) (*mailv1.SendMailReply, error) {
	f.sent = append(f.sent, req)
	if f.err != nil {
		return nil, f.err
	}
	return &mailv1.SendMailReply{MailId: 9001}, nil
}

// fakeAccountClient 记录账号管理请求并返回预设结果。
type fakeAccountClient struct {
	accountv1.AccountClient
	statusReq   *accountv1.AdminSetStatusRequest
	muteReq     *accountv1.AdminSetMuteRequest
	logoutReq   *accountv1.LogoutRequest
	unlockReq   *accountv1.AdminUnlockLoginRequest
	unlockReply *accountv1.AdminUnlockLoginReply
	session     *accountv1.SessionInfo
	logoutVer   int64
	err         error
}

func (f *fakeAccountClient) AdminSetStatus(_ context.Context, req *accountv1.AdminSetStatusRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	f.statusReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.session != nil {
		return f.session, nil
	}
	return &accountv1.SessionInfo{
		PlayerId: req.GetPlayerId(), Status: req.GetStatus(),
		SessionVersion: 2, Exists: true, Changed: true,
	}, nil
}

func (f *fakeAccountClient) AdminSetMute(_ context.Context, req *accountv1.AdminSetMuteRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	f.muteReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.session != nil {
		return f.session, nil
	}
	return &accountv1.SessionInfo{
		PlayerId: req.GetPlayerId(), SessionVersion: 1, MuteUntil: 123456, Exists: true, Changed: true,
	}, nil
}

func (f *fakeAccountClient) AdminUnlockLogin(_ context.Context, req *accountv1.AdminUnlockLoginRequest, _ ...grpc.CallOption) (*accountv1.AdminUnlockLoginReply, error) {
	f.unlockReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.unlockReply != nil {
		return f.unlockReply, nil
	}
	return &accountv1.AdminUnlockLoginReply{
		Ok: true, PlayerId: req.GetPlayerId(), Username: "alice", WasLocked: true,
	}, nil
}

func (f *fakeAccountClient) Logout(_ context.Context, req *accountv1.LogoutRequest, _ ...grpc.CallOption) (*accountv1.LogoutReply, error) {
	f.logoutReq = req
	if f.err != nil {
		return nil, f.err
	}
	version := f.logoutVer
	if version == 0 {
		version = 3
	}
	return &accountv1.LogoutReply{Ok: true, SessionVersion: version}, nil
}

func (f *fakeAccountClient) GetSession(_ context.Context, req *accountv1.GetSessionRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	if f.session != nil {
		return f.session, nil
	}
	return &accountv1.SessionInfo{PlayerId: req.GetPlayerId(), SessionVersion: 3, Exists: true}, nil
}

// testDeps 聚合测试用 repo、数据库与全部下游 fake 客户端。
type testDeps struct {
	db      *gorm.DB
	repo    *repo.Repository
	svc     *Service
	wallet  *fakeWalletClient
	player  *fakePlayerClient
	mail    *fakeMailClient
	inv     *fakeInventoryClient
	account *fakeAccountClient
}

// newTestDeps 使用临时 sqlite 文件创建 admin 服务与 fake 下游，避免测试间数据串扰。
func newTestDeps(t *testing.T) *testDeps {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "admin.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db, db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	d := &testDeps{
		db:      db,
		repo:    r,
		wallet:  &fakeWalletClient{},
		player:  &fakePlayerClient{},
		mail:    &fakeMailClient{},
		inv:     &fakeInventoryClient{},
		account: &fakeAccountClient{},
	}
	d.svc = New(r, d.account, d.player, d.wallet, d.mail, d.inv, zap.NewNop())
	return d
}

// seedAccount 插入一条最小账号行；admin 总览/写操作仅依赖 id/status/session_version/mute_until 列。
// 测试库初始只迁移审计表，这里按真实 global.account 的关键列补建表，避免触碰其他服务模型。
func (d *testDeps) seedAccount(t *testing.T, id int64) {
	t.Helper()
	err := d.db.Exec(`CREATE TABLE IF NOT EXISTS account (
		id INTEGER PRIMARY KEY, status INTEGER, session_version INTEGER, mute_until INTEGER
	)`).Error
	if err != nil {
		t.Fatalf("create account table: %v", err)
	}
	err = d.db.Table("account").Create(map[string]any{
		"id": id, "status": 0, "session_version": 1, "mute_until": 0,
	}).Error
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
}

// listAudits 直接查询审计表，按 id 倒序返回全部记录。
func (d *testDeps) listAudits(t *testing.T) []model.AuditLog {
	t.Helper()
	var rows []model.AuditLog
	if err := d.db.Order("id DESC").Find(&rows).Error; err != nil {
		t.Fatalf("list audits: %v", err)
	}
	return rows
}

// TestGrantRewardValidationAndAudit 验证发奖参数校验、幂等键透传与成功/失败均写审计。
func TestGrantRewardValidationAndAudit(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedAccount(t, 1001)
	meta := &adminv1.AuditMeta{Operator: "admin_token", ClientIp: "127.0.0.1", RequestId: "req-1"}

	resp, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: 10, Diamond: 5, Exp: 20,
		Items: []*adminv1.RewardItem{{ItemId: 1, Count: 2}},
		BizId: "biz-grant-1", Audit: meta,
	})
	if err != nil || !resp.GetOk() || resp.GetBizId() != "biz-grant-1" ||
		resp.GetGold() != 10 || resp.GetDiamond() != 5 || resp.GetExp() != 20 || len(resp.GetItems()) != 1 {
		t.Fatalf("grant reward unexpected: reply=%+v err=%v", resp, err)
	}
	if len(d.wallet.credits) != 2 ||
		d.wallet.credits[0].GetCurrency() != "gold" || d.wallet.credits[1].GetCurrency() != "diamond" ||
		d.wallet.credits[0].GetBizType() != adminGrantBizType || d.wallet.credits[0].GetBizId() != "biz-grant-1" {
		t.Fatalf("wallet credits unexpected: %+v", d.wallet.credits)
	}
	if len(d.player.rewards) != 1 || d.player.rewards[0].GetExp() != 20 || d.player.rewards[0].GetBizId() != "biz-grant-1" {
		t.Fatalf("player reward unexpected: %+v", d.player.rewards)
	}
	if len(d.inv.adds) != 1 || d.inv.adds[0].GetBizId() != "biz-grant-1:item:1" ||
		d.inv.adds[0].GetItemId() != 1 || d.inv.adds[0].GetCount() != 2 {
		t.Fatalf("inventory add unexpected: %+v", d.inv.adds)
	}
	// 重复提交同一 biz_id 由下游幂等去重，admin 再次编排成功并记录第二条审计。
	if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: 10, BizId: "biz-grant-1", Audit: meta,
	}); err != nil {
		t.Fatalf("retry grant reward: %v", err)
	}
	if len(d.wallet.credits) != 3 {
		t.Fatalf("retry should call downstream again for idempotent dedupe: credits=%d", len(d.wallet.credits))
	}

	invalidCases := []*adminv1.GrantRewardRequest{
		{PlayerId: 1001, Gold: 1},                                    // 缺 biz_id
		{PlayerId: 1001, BizId: "biz-empty"},                         // 空奖励
		{PlayerId: 1001, Gold: maxGrantAmount + 1, BizId: "biz-big"}, // 超上限
		{PlayerId: 1001, Gold: -1, BizId: "biz-neg"},                 // 负数
		{PlayerId: 1001, Items: []*adminv1.RewardItem{{ItemId: 1, Count: 1}, {ItemId: 1, Count: 2}}, BizId: "biz-dup"}, // 重复道具
	}
	for _, req := range invalidCases {
		if _, err := d.svc.GrantReward(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid grant %+v code=%v want InvalidArgument", req, status.Code(err))
		}
	}
	if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{PlayerId: 2002, Gold: 1, BizId: "biz-missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}

	rows := d.listAudits(t)
	success, failed := 0, 0
	for _, r := range rows {
		if r.Action != "grant_reward" || r.TargetType != "player" || r.Operator != "admin_token" {
			t.Fatalf("audit row unexpected: %+v", r)
		}
		switch r.Result {
		case auditResultSuccess:
			success++
		case auditResultFailed:
			failed++
		}
	}
	if success != 2 || failed != len(invalidCases)+1 {
		t.Fatalf("audit counts success=%d failed=%d want 2/%d", success, failed, len(invalidCases)+1)
	}
}

// TestSendMailValidationAndForwarding 验证发邮件参数校验、强制 biz_id 透传与下游错误映射。
func TestSendMailValidationAndForwarding(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedAccount(t, 1001)

	resp, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{
		PlayerId: 1001, Title: "补偿", Content: "content", Gold: 10, Diamond: 2,
		ItemId: 1, ItemCount: 3, ExpireAt: 9999999999, BizId: "biz-mail-1",
	})
	if err != nil || resp.GetMailId() != 9001 || resp.GetBizId() != "biz-mail-1" {
		t.Fatalf("send mail unexpected: reply=%+v err=%v", resp, err)
	}
	if len(d.mail.sent) != 1 || d.mail.sent[0].GetBizId() != "biz-mail-1" ||
		d.mail.sent[0].GetTitle() != "补偿" || d.mail.sent[0].GetItemId() != 1 || d.mail.sent[0].GetItemCount() != 3 {
		t.Fatalf("send mail request unexpected: %+v", d.mail.sent)
	}

	badCases := []*adminv1.SendPlayerMailRequest{
		{PlayerId: 1001, Title: "t", BizId: ""},                            // 缺 biz_id
		{PlayerId: 1001, Title: "", BizId: "b1"},                           // 缺标题
		{PlayerId: 1001, Title: "t", Gold: -1, BizId: "b2"},                // 负奖励
		{PlayerId: 1001, Title: "t", ItemId: 1, ItemCount: 0, BizId: "b3"}, // 只传 item_id
		{PlayerId: 1001, Title: "t", ExpireAt: 1, BizId: "b4"},             // 已过期
		{PlayerId: 1001, Title: strings.Repeat("字", 129), BizId: "b5"},     // 标题过长
	}
	for _, req := range badCases {
		if _, err := d.svc.SendMail(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid mail %+v code=%v want InvalidArgument", req, status.Code(err))
		}
	}
	if _, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{PlayerId: 2002, Title: "t", BizId: "b6"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}
	// 下游已是 FailedPrecondition 等业务错误时保留状态码，便于网关映射。
	d.mail.err = status.Error(codes.FailedPrecondition, "mail limit reached")
	if _, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{PlayerId: 1001, Title: "t", BizId: "b7"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("downstream error code=%v want FailedPrecondition", status.Code(err))
	}
}

// TestAccountControls 验证封禁/解封/踢下线/禁言的编排、参数校验、审计与不存在账号处理。
func TestAccountControls(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	meta := &adminv1.AuditMeta{Operator: "admin_token", RequestId: "req-acc"}

	ban, err := d.svc.BanAccount(ctx, &adminv1.BanAccountRequest{PlayerId: 1001, Audit: meta})
	if err != nil || ban.GetState().GetStatus() != 1 || ban.GetState().GetSessionVersion() != 2 || !ban.GetChanged() {
		t.Fatalf("ban unexpected: reply=%+v err=%v", ban, err)
	}
	if d.account.statusReq.GetStatus() != 1 || d.account.statusReq.GetPlayerId() != 1001 {
		t.Fatalf("ban request unexpected: %+v", d.account.statusReq)
	}
	if _, err := d.svc.UnbanAccount(ctx, &adminv1.UnbanAccountRequest{PlayerId: 1001, Audit: meta}); err != nil ||
		d.account.statusReq.GetStatus() != 0 {
		t.Fatalf("unban unexpected: req=%+v err=%v", d.account.statusReq, err)
	}
	if _, err := d.svc.BanAccount(ctx, &adminv1.BanAccountRequest{PlayerId: 0}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero player code=%v want InvalidArgument", status.Code(err))
	}

	kick, err := d.svc.KickAccount(ctx, &adminv1.KickAccountRequest{PlayerId: 1001, Audit: meta})
	if err != nil || !kick.GetChanged() || kick.GetState().GetPlayerId() != 1001 || d.account.logoutReq.GetPlayerId() != 1001 {
		t.Fatalf("kick unexpected: reply=%+v req=%+v err=%v", kick, d.account.logoutReq, err)
	}
	if _, err := d.svc.KickAccount(ctx, &adminv1.KickAccountRequest{PlayerId: 0}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("kick zero player code=%v want InvalidArgument", status.Code(err))
	}

	mute, err := d.svc.MuteAccount(ctx, &adminv1.MuteAccountRequest{PlayerId: 1001, DurationSeconds: 60, Audit: meta})
	if err != nil || mute.GetState().GetMuteUntil() != 123456 || d.account.muteReq.GetDurationSeconds() != 60 {
		t.Fatalf("mute unexpected: reply=%+v req=%+v err=%v", mute, d.account.muteReq, err)
	}
	if _, err := d.svc.MuteAccount(ctx, &adminv1.MuteAccountRequest{PlayerId: 1001, DurationSeconds: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative mute code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := d.svc.MuteAccount(ctx, &adminv1.MuteAccountRequest{PlayerId: 1001, DurationSeconds: maxMuteDurationSeconds + 1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversize mute code=%v want InvalidArgument", status.Code(err))
	}

	// 账号服务返回不存在时映射为 NotFound；服务不可用保留 Unavailable。
	d.account.session = &accountv1.SessionInfo{PlayerId: 2002, Exists: false}
	if _, err := d.svc.BanAccount(ctx, &adminv1.BanAccountRequest{PlayerId: 2002}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}
	d.account.session = nil
	d.account.err = errors.New("dial failed")
	if _, err := d.svc.KickAccount(ctx, &adminv1.KickAccountRequest{PlayerId: 1001}); status.Code(err) != codes.Unavailable {
		t.Fatalf("kick downstream error code=%v want Unavailable", status.Code(err))
	}
	d.account.err = nil

	rows := d.listAudits(t)
	wantActions := map[string]bool{
		"ban_account": true, "unban_account": true, "kick_account": true, "mute_account": true,
	}
	for _, r := range rows {
		if !wantActions[r.Action] {
			t.Fatalf("unexpected audit action %q", r.Action)
		}
	}
	if len(rows) < 8 {
		t.Fatalf("audit rows=%d want at least 8 (success+failure)", len(rows))
	}
}

// TestUnlockLoginOrchestrationAndPermission 验证解除登录锁的编排、参数校验、审计及服务端权限二次校验。
func TestUnlockLoginOrchestrationAndPermission(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	meta := &adminv1.AuditMeta{Operator: "admin_token", RequestId: "req-unlock"}

	reply, err := d.svc.UnlockLogin(ctx, &adminv1.UnlockLoginRequest{PlayerId: 1001, Audit: meta})
	if err != nil || !reply.GetOk() || reply.GetPlayerId() != 1001 ||
		reply.GetUsername() != "alice" || !reply.GetWasLocked() {
		t.Fatalf("unlock unexpected: reply=%+v err=%v", reply, err)
	}
	if d.account.unlockReq.GetPlayerId() != 1001 {
		t.Fatalf("unlock downstream request unexpected: %+v", d.account.unlockReq)
	}

	// 非法玩家 ID 不下发下游并写失败审计。
	d.account.unlockReq = nil
	if _, err := d.svc.UnlockLogin(ctx, &adminv1.UnlockLoginRequest{PlayerId: 0, Audit: meta}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero player code=%v want InvalidArgument", status.Code(err))
	}
	if d.account.unlockReq != nil {
		t.Fatal("invalid player should not call account service")
	}

	// 下游返回 ok=false 映射 FailedPrecondition。
	d.account.unlockReply = &accountv1.AdminUnlockLoginReply{Ok: false}
	if _, err := d.svc.UnlockLogin(ctx, &adminv1.UnlockLoginRequest{PlayerId: 1001, Audit: meta}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ok=false code=%v want FailedPrecondition", status.Code(err))
	}
	d.account.unlockReply = nil

	// 下游故障保留 Unavailable。
	d.account.err = errors.New("dial failed")
	if _, err := d.svc.UnlockLogin(ctx, &adminv1.UnlockLoginRequest{PlayerId: 1001, Audit: meta}); status.Code(err) != codes.Unavailable {
		t.Fatalf("downstream error code=%v want Unavailable", status.Code(err))
	}
	d.account.err = nil

	// 服务端权限二次校验：客服无 player:account，直接调用内部 gRPC 也被拒绝且不触发下游。
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "admin", "admin123456"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, super := loginAdmin(t, d, "admin", "admin123456")
	support := createAdminWithRole(t, d, super, "support1", "support-pass-1", "support")
	d.account.unlockReq = nil
	if _, err := d.svc.UnlockLogin(ctx, &adminv1.UnlockLoginRequest{
		PlayerId: 1001, Audit: adminMeta(support),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support unlock code=%v want PermissionDenied", status.Code(err))
	}
	if d.account.unlockReq != nil {
		t.Fatal("unauthorized unlock should not call account service")
	}

	// 成功与失败路径均写审计，且真实管理员操作记录 operator_id。
	rows := d.listAudits(t)
	var unlockRows int
	for _, r := range rows {
		if r.Action != "unlock_login" {
			continue
		}
		unlockRows++
		if r.Operator == "support1" && r.OperatorID != support.GetId() {
			t.Fatalf("support audit operator_id=%d want %d", r.OperatorID, support.GetId())
		}
	}
	if unlockRows < 5 {
		t.Fatalf("unlock audit rows=%d want at least 5", unlockRows)
	}
}

// TestRecordAuditAndListAuditLogs 验证审计上报的脱敏/归一化、分页游标与筛选项。
func TestRecordAuditAndListAuditLogs(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()

	if _, err := d.svc.RecordAudit(ctx, &adminv1.RecordAuditRequest{Action: ""}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty action code=%v want InvalidArgument", status.Code(err))
	}
	id1, err := d.svc.RecordAudit(ctx, &adminv1.RecordAuditRequest{
		Action: "create_global_mail", TargetType: "global_mail", TargetId: 11,
		Operator: "", ParamsJson: `{"title":"补偿","password":"secret-value","token":"token-value"}`,
		Result: "weird", ErrorMessage: strings.Repeat("e", 300),
		ClientIp: "127.0.0.1", RequestId: "req-1",
	})
	if err != nil || id1.GetId() == 0 {
		t.Fatalf("record audit 1: reply=%+v err=%v", id1, err)
	}
	id2, err := d.svc.RecordAudit(ctx, &adminv1.RecordAuditRequest{
		Action: "create_global_mail", TargetType: "global_mail", TargetId: 12, ParamsJson: "not-json",
	})
	if err != nil {
		t.Fatalf("record audit 2: %v", err)
	}
	if id2.GetId() <= id1.GetId() {
		t.Fatalf("ids should increase: %d then %d", id1.GetId(), id2.GetId())
	}

	var first model.AuditLog
	if err := d.db.First(&first, id1.GetId()).Error; err != nil {
		t.Fatalf("load audit: %v", err)
	}
	if first.Operator != defaultOperator || first.Result != auditResultFailed || len(first.ErrorMessage) > 258 ||
		strings.Contains(first.ParamsJSON, "secret-value") || strings.Contains(first.ParamsJSON, "token-value") ||
		!strings.Contains(first.ParamsJSON, "[REDACTED]") {
		t.Fatalf("recorded audit not normalized: %+v", first)
	}
	var second model.AuditLog
	if err := d.db.First(&second, id2.GetId()).Error; err != nil {
		t.Fatalf("load second audit: %v", err)
	}
	if second.Result != auditResultSuccess || second.ParamsJSON != `{"_invalid":true}` {
		t.Fatalf("second audit unexpected: %+v", second)
	}

	// 第一页只取 1 条并判断还有下一页，第二页按 before_id 继续。
	page1, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{
		Action: "create_global_mail", TargetType: "global_mail", TargetId: 11, Limit: 1,
	})
	if err != nil || len(page1.GetEntries()) != 1 || page1.GetEntries()[0].GetId() != id1.GetId() ||
		page1.GetHasMore() || page1.GetNextBeforeId() != id1.GetId() {
		t.Fatalf("filtered audit page unexpected: %+v err=%v", page1, err)
	}
	pageAll, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Limit: 1})
	if err != nil || len(pageAll.GetEntries()) != 1 || !pageAll.GetHasMore() || pageAll.GetNextBeforeId() != id2.GetId() {
		t.Fatalf("first page unexpected: %+v err=%v", pageAll, err)
	}
	page2, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Limit: 1, BeforeId: pageAll.GetNextBeforeId()})
	if err != nil || len(page2.GetEntries()) != 1 || page2.GetEntries()[0].GetId() != id1.GetId() || page2.GetHasMore() {
		t.Fatalf("second page unexpected: %+v err=%v", page2, err)
	}
	if _, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{BeforeId: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative before_id code=%v want InvalidArgument", status.Code(err))
	}

	// 落库失败时 RecordAudit 返回 Internal；recordAction 仅记日志不阻断业务。
	if sqlDB, err := d.db.DB(); err == nil {
		_ = sqlDB.Close()
	} else {
		t.Fatalf("get sql db: %v", err)
	}
	if _, err := d.svc.RecordAudit(ctx, &adminv1.RecordAuditRequest{Action: "x"}); status.Code(err) != codes.Internal {
		t.Fatalf("audit persistence failure code=%v want Internal", status.Code(err))
	}
	d.svc.recordAction(ctx, nil, "x", "player", 1, map[string]any{"k": "v"}, nil)
}

// TestGetPlayerOverview 验证跨库只读总览的数据拼装、limit 截断与账号不存在语义。
func TestGetPlayerOverview(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.db.AutoMigrate(
		&model.AccountRead{}, &model.PlayerRead{}, &model.StageProgressRead{},
		&model.RewardClaimRead{}, &model.PlayerItemRead{}, &model.PlayerTowerRead{},
		&model.MailRead{}, &model.GlobalMailClaimRead{},
		&model.GlobalMailRead{}, &model.ShopOrderRead{}, &model.PaymentOrderRead{},
		&model.RiskEventRead{},
	); err != nil {
		t.Fatalf("auto migrate overview tables: %v", err)
	}
	// 真实表由其他服务管理，测试补上 repo 查询依赖的列/联查表。
	if err := d.db.Exec("ALTER TABLE global_mail_claim ADD COLUMN updated_at DATETIME").Error; err != nil {
		t.Fatalf("alter global_mail_claim: %v", err)
	}
	if err := d.db.Exec(`CREATE TABLE player_mail (
		player_id INTEGER, mail_id INTEGER, is_read BOOLEAN DEFAULT 0,
		claimed BOOLEAN DEFAULT 0, status TEXT DEFAULT 'unclaimed'
	)`).Error; err != nil {
		t.Fatalf("create player_mail: %v", err)
	}
	// 钱包余额与账本表由 wallet 服务维护，admin 只读投影不建模型，测试按真实列补建。
	for _, table := range []string{"gold_account", "diamond_account"} {
		if err := d.db.Exec("CREATE TABLE " + table + " (player_id INTEGER, balance INTEGER)").Error; err != nil {
			t.Fatalf("create %s: %v", table, err)
		}
	}
	for _, table := range []string{"gold_ledger", "diamond_ledger"} {
		if err := d.db.Exec(`CREATE TABLE ` + table + ` (
			id INTEGER PRIMARY KEY, player_id INTEGER, biz_type TEXT, biz_id TEXT,
			amount INTEGER, balance_after INTEGER, created_at DATETIME
		)`).Error; err != nil {
			t.Fatalf("create %s: %v", table, err)
		}
	}

	d.seedAccount(t, 1001)
	created := "2026-01-02 03:04:05"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed overview: %v", err)
		}
	}
	must(d.db.Create(&model.PlayerRead{ID: 1001, Nickname: "勇者", Avatar: "a.png", Level: 7, Exp: 88, Gold: 10, Diamond: 20}).Error)
	must(d.db.Create(&model.StageProgressRead{PlayerID: 1001, StageID: 1, Stars: 3, BestTicks: 42}).Error)
	must(d.db.Create(&model.RewardClaimRead{ID: 1, PlayerID: 1001, StageID: 1, ClaimType: "first_clear", BizID: "b"}).Error)
	must(d.db.Create(&model.PlayerItemRead{PlayerID: 1001, ItemID: 1, Count: 2}).Error)
	must(d.db.Create(&model.PlayerTowerRead{PlayerID: 1001, TowerID: 1, Level: 3}).Error)
	must(d.db.Exec("INSERT INTO gold_account (player_id, balance) VALUES (1001, 500)").Error)
	must(d.db.Exec("INSERT INTO diamond_account (player_id, balance) VALUES (1001, 60)").Error)
	must(d.db.Exec(`INSERT INTO gold_ledger (id, player_id, biz_type, biz_id, amount, balance_after)
		VALUES (1, 1001, 'grant', 'b1', 100, 500)`).Error)
	must(d.db.Exec(`INSERT INTO diamond_ledger (id, player_id, biz_type, biz_id, amount, balance_after)
		VALUES (2, 1001, 'grant', 'b2', 60, 60)`).Error)
	must(d.db.Exec(`INSERT INTO mail (id, player_id, title, gold, diamond, item_id, item_count, expire_at, created_at)
		VALUES (501, 1001, '个人邮件', 10, 1, 2, 3, 0, '` + created + `')`).Error)
	must(d.db.Exec(`INSERT INTO player_mail (player_id, mail_id, is_read, claimed, status)
		VALUES (1001, 501, 1, 1, 'completed')`).Error)
	must(d.db.Exec(`INSERT INTO global_mail (id, title, reward_json, expire_at, created_at)
		VALUES (601, '全服邮件', '{"gold":7,"items":[{"item_id":3,"count":4}]}', 0, '` + created + `')`).Error)
	must(d.db.Exec(`INSERT INTO global_mail_claim (player_id, global_mail_id, is_read, status, claimed_at, created_at, updated_at)
		VALUES (1001, 601, 1, 'completed', 12345, '` + created + `', '` + created + `')`).Error)
	must(d.db.Exec(`INSERT INTO shop_order (id, player_id, biz_id, product_id, currency, price, reward_json, status, reason, retry_count)
		VALUES ('so-1', 1001, 'b', 'p1', 'gold', 100, '{}', 'paid', '', 0)`).Error)
	must(d.db.Exec(`INSERT INTO payment_order (id, player_id, product_id, amount, gold, item_id, item_count, status, channel, paid_at)
		VALUES ('po-1', 1001, 'p1', 600, 100, 1, 2, 'delivered', 'mock', 99)`).Error)
	for i := 0; i < 3; i++ {
		must(d.db.Create(&model.RiskEventRead{ID: int64(i + 1), PlayerID: 1001, EventType: "e", BattleID: "b", Severity: "low", Detail: "d"}).Error)
	}

	reply, err := d.svc.GetPlayerOverview(ctx, &adminv1.GetPlayerOverviewRequest{PlayerId: 1001, Limit: 2})
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if reply.GetAccount().GetPlayerId() != 1001 || !reply.GetAccount().GetExists() ||
		reply.GetAccount().GetSessionVersion() != 1 {
		t.Fatalf("overview account unexpected: %+v", reply.GetAccount())
	}
	if p := reply.GetProfile(); p == nil || p.GetNickname() != "勇者" || p.GetLevel() != 7 || p.GetExp() != 88 {
		t.Fatalf("overview profile unexpected: %+v", p)
	}
	if reply.GetGoldBalance() != 500 || reply.GetDiamondBalance() != 60 {
		t.Fatalf("balances unexpected: gold=%d diamond=%d", reply.GetGoldBalance(), reply.GetDiamondBalance())
	}
	if len(reply.GetStageProgress()) != 1 || reply.GetStageProgress()[0].GetStars() != 3 ||
		len(reply.GetRewardClaims()) != 1 || len(reply.GetItems()) != 1 || len(reply.GetTowers()) != 1 {
		t.Fatalf("progress/assets unexpected: %+v", reply)
	}
	if len(reply.GetGoldLedger()) != 1 || len(reply.GetDiamondLedger()) != 1 ||
		reply.GetGoldLedger()[0].GetBalanceAfter() != 500 {
		t.Fatalf("ledger unexpected: gold=%+v diamond=%+v", reply.GetGoldLedger(), reply.GetDiamondLedger())
	}
	if len(reply.GetMails()) != 2 {
		t.Fatalf("merged mails=%d want 2: %+v", len(reply.GetMails()), reply.GetMails())
	}
	var foundGlobal bool
	for _, m := range reply.GetMails() {
		if m.GetIsGlobal() && m.GetTitle() == "全服邮件" && m.GetGold() == 7 &&
			m.GetItemId() == 3 && m.GetItemCount() == 4 && m.GetClaimed() && m.GetRead() {
			foundGlobal = true
		}
		if !m.GetIsGlobal() && m.GetTitle() == "个人邮件" && m.GetClaimed() && m.GetRead() {
			foundGlobal = true
		}
	}
	if !foundGlobal || len(reply.GetShopOrders()) != 1 || len(reply.GetPaymentOrders()) != 1 ||
		reply.GetShopOrders()[0].GetOrderId() != "so-1" || reply.GetPaymentOrders()[0].GetOrderId() != "po-1" {
		t.Fatalf("mail/order fields unexpected: mails=%+v shop=%+v pay=%+v",
			reply.GetMails(), reply.GetShopOrders(), reply.GetPaymentOrders())
	}
	// limit=2 时风险事件最多返回 2 条。
	if len(reply.GetRiskEvents()) != 2 {
		t.Fatalf("risk events=%d want 2 (limit)", len(reply.GetRiskEvents()))
	}

	if _, err := d.svc.GetPlayerOverview(ctx, &adminv1.GetPlayerOverviewRequest{PlayerId: 0}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero player code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := d.svc.GetPlayerOverview(ctx, &adminv1.GetPlayerOverviewRequest{PlayerId: 2002}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}
	if normalizeLimit(0) != defaultListLimit || normalizeLimit(-1) != defaultListLimit || normalizeLimit(maxListLimit+1) != maxListLimit {
		t.Fatalf("normalizeLimit unexpected: %d %d %d", normalizeLimit(0), normalizeLimit(-1), normalizeLimit(maxListLimit+1))
	}
}
