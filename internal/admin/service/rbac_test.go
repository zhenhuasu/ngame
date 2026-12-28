package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/model"
)

// breakGlassMeta 返回模拟静态 X-Admin-Token 的审计身份（operator_id=0）。
func breakGlassMeta(operator string) *adminv1.AuditMeta {
	return &adminv1.AuditMeta{Operator: operator, OperatorId: 0, ClientIp: "127.0.0.1", RequestId: "req-test"}
}

// adminMeta 返回带真实管理员身份与会话校验所需的审计上下文。
func adminMeta(profile *adminv1.AdminProfile) *adminv1.AuditMeta {
	return &adminv1.AuditMeta{
		Operator: profile.GetUsername(), OperatorId: profile.GetId(),
		ClientIp: "127.0.0.1", RequestId: "req-test",
	}
}

// loginAdmin 登录指定用户名并返回会话 token 与资料。
func loginAdmin(t *testing.T, d *testDeps, username, password string) (string, *adminv1.AdminProfile) {
	t.Helper()
	reply, err := d.svc.AdminLogin(context.Background(), &adminv1.AdminLoginRequest{
		Username: username, Password: password, ClientIp: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("login %s: %v", username, err)
	}
	if reply.GetToken() == "" || reply.GetProfile() == nil {
		t.Fatalf("login %s unexpected reply: %+v", username, reply)
	}
	return reply.GetToken(), reply.GetProfile()
}

// createAdminWithRole 通过超管会话创建管理员并返回其资料。
func createAdminWithRole(t *testing.T, d *testDeps, operator *adminv1.AdminProfile, username, password string, roles ...string) *adminv1.AdminProfile {
	t.Helper()
	profile, err := d.svc.CreateAdmin(context.Background(), &adminv1.CreateAdminRequest{
		Username: username, Password: password, Roles: roles, Audit: adminMeta(operator),
	})
	if err != nil {
		t.Fatalf("create admin %s: %v", username, err)
	}
	return profile
}

// TestRBACBootstrapLoginSessionAndLogout 验证内置角色初始化、初始超管幂等、登录只落 token 哈希与登出撤销。
func TestRBACBootstrapLoginSessionAndLogout(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	// 幂等：重复初始化不报错、不重复插入
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("second init rbac: %v", err)
	}
	var roleCount int64
	if err := d.db.Model(&model.AdminRole{}).Count(&roleCount).Error; err != nil || roleCount != int64(len(builtinAdminRoles)) {
		t.Fatalf("role count = %d err=%v", roleCount, err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "admin", "admin123456"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	// 重复 bootstrap 不覆盖已有密码
	if err := d.svc.BootstrapAdmin(ctx, "admin", "another-pass-1"); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if _, err := d.svc.AdminLogin(ctx, &adminv1.AdminLoginRequest{Username: "admin", Password: "another-pass-1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("overwritten password should fail: %v", err)
	}
	// 空配置 bootstrap 跳过（生产未注入环境变量场景）
	if err := d.svc.BootstrapAdmin(ctx, "", ""); err != nil {
		t.Fatalf("empty bootstrap should noop: %v", err)
	}
	// 密码/用户名非法
	if err := d.svc.BootstrapAdmin(ctx, "ab", "admin123456"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short username want InvalidArgument, got %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "admin2", "short"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short password want InvalidArgument, got %v", err)
	}

	// 错误密码/不存在账号统一返回 Unauthenticated，且失败审计不包含明文密码
	if _, err := d.svc.AdminLogin(ctx, &adminv1.AdminLoginRequest{Username: "admin", Password: "wrong-password"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong password want Unauthenticated, got %v", err)
	}
	if _, err := d.svc.AdminLogin(ctx, &adminv1.AdminLoginRequest{Username: "nobody", Password: "whatever-pass"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unknown user want Unauthenticated, got %v", err)
	}
	var failedLogin model.AuditLog
	if err := d.db.Where("action = ? AND result = ?", "admin_login", auditResultFailed).Order("id ASC").Take(&failedLogin).Error; err != nil {
		t.Fatalf("load failed login audit: %v", err)
	}
	if containsAny(failedLogin.ParamsJSON, []string{"wrong-password", "whatever-pass"}) {
		t.Fatalf("audit must not contain plaintext password: %s", failedLogin.ParamsJSON)
	}

	token, profile := loginAdmin(t, d, "admin", "admin123456")
	if profile.GetUsername() != "admin" || len(profile.GetRoles()) != 1 || profile.GetRoles()[0] != "super_admin" ||
		!hasPermission(profile.GetPermissions(), permAll) {
		t.Fatalf("profile = %+v", profile)
	}
	// 数据库仅保存 token 的 SHA-256 哈希，不落明文
	var sessions []model.AdminSession
	if err := d.db.Find(&sessions).Error; err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v err=%v", sessions, err)
	}
	if sessions[0].TokenHash != hashAdminToken(token) || sessions[0].TokenHash == token {
		t.Fatalf("session token hash = %s, want sha256 of token", sessions[0].TokenHash)
	}
	var userRow model.AdminUser
	if err := d.db.First(&userRow, profile.GetId()).Error; err != nil {
		t.Fatalf("load admin user: %v", err)
	}
	if userRow.PasswordHash == "admin123456" || userRow.PasswordHash == "" {
		t.Fatalf("password hash not stored properly: %q", userRow.PasswordHash)
	}

	verified, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: token})
	if err != nil || verified.GetId() != profile.GetId() || verified.GetExpiresAt() != profile.GetExpiresAt() {
		t.Fatalf("verify session = %+v err=%v", verified, err)
	}
	me, err := d.svc.GetAdminMe(ctx, &adminv1.GetAdminMeRequest{Token: token})
	if err != nil || me.GetUsername() != "admin" {
		t.Fatalf("get me = %+v err=%v", me, err)
	}
	if _, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: "invalid"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("invalid token want Unauthenticated, got %v", err)
	}

	if reply, err := d.svc.AdminLogout(ctx, &adminv1.AdminLogoutRequest{Token: token, Audit: breakGlassMeta("admin_token")}); err != nil || !reply.GetOk() {
		t.Fatalf("logout = %+v err=%v", reply, err)
	}
	if _, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: token}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked token want Unauthenticated, got %v", err)
	}
	// 重复登出幂等
	if reply, err := d.svc.AdminLogout(ctx, &adminv1.AdminLogoutRequest{Token: token}); err != nil || !reply.GetOk() {
		t.Fatalf("duplicate logout = %+v err=%v", reply, err)
	}
	if _, err := d.svc.AdminLogout(ctx, &adminv1.AdminLogoutRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty token logout want InvalidArgument, got %v", err)
	}
	// 登出审计记录真实管理员 ID
	var logoutAudit model.AuditLog
	if err := d.db.Where("action = ?", "admin_logout").Order("id ASC").Take(&logoutAudit).Error; err != nil {
		t.Fatalf("load logout audit: %v", err)
	}
	if logoutAudit.OperatorID != profile.GetId() || logoutAudit.Operator != "admin" {
		t.Fatalf("logout audit identity = %+v", logoutAudit)
	}
}

// containsAny 判断 JSON 文本是否包含任一敏感明文片段。
func containsAny(text string, needles []string) bool {
	for _, n := range needles {
		if n != "" && len(text) >= len(n) {
			for i := 0; i+len(n) <= len(text); i++ {
				if text[i:i+len(n)] == n {
					return true
				}
			}
		}
	}
	return false
}

// TestAuthorizeMetaPermission 验证会话管理员请求的服务端权限二次校验与静态 break-glass 兼容。
func TestAuthorizeMetaPermission(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "admin", "admin123456"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, super := loginAdmin(t, d, "admin", "admin123456")
	support := createAdminWithRole(t, d, super, "support1", "support-pass-1", "support")
	supportToken, supportProfile := loginAdmin(t, d, "support1", "support-pass-1")
	if supportProfile.GetId() != support.GetId() || !hasPermission(supportProfile.GetPermissions(), permOrderRead) ||
		hasPermission(supportProfile.GetPermissions(), permRBACManage) {
		t.Fatalf("support profile perms unexpected: %+v", supportProfile)
	}

	// 静态 break-glass（operator_id=0）不查库直接放行，保持旧调用兼容
	if _, err := d.svc.ListAdmins(ctx, &adminv1.ListAdminsRequest{Audit: breakGlassMeta("admin_token")}); err != nil {
		t.Fatalf("break-glass list admins: %v", err)
	}
	// 会话管理员缺 rbac:manage 被拒绝
	if _, err := d.svc.ListAdmins(ctx, &adminv1.ListAdminsRequest{Audit: adminMeta(supportProfile)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support list admins want PermissionDenied, got %v", err)
	}
	// 即使绕过网关直接调内部 gRPC，缺 player:account 也被服务端拒绝
	d.seedAccount(t, 9001)
	if _, err := d.svc.BanAccount(ctx, &adminv1.BanAccountRequest{PlayerId: 9001, Audit: adminMeta(supportProfile)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support ban want PermissionDenied, got %v", err)
	}
	// support 具备 audit:read，可查审计日志
	if _, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Audit: adminMeta(supportProfile)}); err != nil {
		t.Fatalf("support list audits: %v", err)
	}
	// 用户名与 operator_id 不一致拒绝，防止伪造身份头
	spoof := &adminv1.AuditMeta{Operator: "admin", OperatorId: supportProfile.GetId()}
	if _, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Audit: spoof}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("identity mismatch want Unauthenticated, got %v", err)
	}
	// 未知管理员 ID 拒绝
	if _, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Audit: &adminv1.AuditMeta{Operator: "ghost", OperatorId: 9999}}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unknown admin id want Unauthenticated, got %v", err)
	}
	// 停止启用（禁用）后会话与请求立即失效
	if _, err := d.svc.SetAdminStatus(ctx, &adminv1.SetAdminStatusRequest{
		AdminId: supportProfile.GetId(), Status: "disabled", Audit: adminMeta(super),
	}); err != nil {
		t.Fatalf("disable support: %v", err)
	}
	if _, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: supportToken}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("disabled admin session want Unauthenticated, got %v", err)
	}
	if _, err := d.svc.ListAuditLogs(ctx, &adminv1.ListAuditLogsRequest{Audit: adminMeta(supportProfile)}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("disabled admin call want Unauthenticated, got %v", err)
	}
	// 被禁用账号登录失败
	if _, err := d.svc.AdminLogin(ctx, &adminv1.AdminLoginRequest{Username: "support1", Password: "support-pass-1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("disabled login want Unauthenticated, got %v", err)
	}
}

// TestLastSuperAdminProtection 验证最后一个启用态超管不能被禁用或降级，且角色变更撤销会话。
func TestLastSuperAdminProtection(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "root", "root-pass-001"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, root := loginAdmin(t, d, "root", "root-pass-001")

	if _, err := d.svc.SetAdminStatus(ctx, &adminv1.SetAdminStatusRequest{
		AdminId: root.GetId(), Status: "disabled", Audit: adminMeta(root),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disable last super admin want FailedPrecondition, got %v", err)
	}
	if _, err := d.svc.SetAdminRoles(ctx, &adminv1.SetAdminRolesRequest{
		AdminId: root.GetId(), Roles: []string{"admin"}, Audit: adminMeta(root),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("demote last super admin want FailedPrecondition, got %v", err)
	}
	// 失败被拒绝后原角色与状态保持不变
	roles, err := d.repo.GetAdminUserRoles(ctx, root.GetId())
	if err != nil || len(roles) != 1 || roles[0] != "super_admin" {
		t.Fatalf("root roles after rejected change = %v err=%v", roles, err)
	}

	// 新增第二个启用超管后可以禁用第一个
	second := createAdminWithRole(t, d, root, "root2", "root2-pass-001", "super_admin")
	secondToken, _ := loginAdmin(t, d, "root2", "root2-pass-001")
	disabled, err := d.svc.SetAdminStatus(ctx, &adminv1.SetAdminStatusRequest{
		AdminId: root.GetId(), Status: "disabled", Audit: adminMeta(second),
	})
	if err != nil || disabled.GetStatus() != "disabled" {
		t.Fatalf("disable non-last super admin = %+v err=%v", disabled, err)
	}
	// 现在 second 是最后启用超管：禁止禁用/降级
	if _, err := d.svc.SetAdminRoles(ctx, &adminv1.SetAdminRolesRequest{
		AdminId: second.GetId(), Roles: []string{"operator"}, Audit: adminMeta(second),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("demote last active super admin want FailedPrecondition, got %v", err)
	}
	// 重新启用 root 后可降级 second，且 second 全部会话被撤销
	if _, err := d.svc.SetAdminStatus(ctx, &adminv1.SetAdminStatusRequest{
		AdminId: root.GetId(), Status: "active", Audit: adminMeta(second),
	}); err != nil {
		t.Fatalf("reactivate root: %v", err)
	}
	demoted, err := d.svc.SetAdminRoles(ctx, &adminv1.SetAdminRolesRequest{
		AdminId: second.GetId(), Roles: []string{"operator"}, Audit: adminMeta(second),
	})
	if err != nil || len(demoted.GetRoles()) != 1 || demoted.GetRoles()[0] != "operator" {
		t.Fatalf("demote second = %+v err=%v", demoted, err)
	}
	if _, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: secondToken}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("session after role change want Unauthenticated, got %v", err)
	}

	// 创建管理员参数校验与重置密码撤销会话
	if _, err := d.svc.CreateAdmin(ctx, &adminv1.CreateAdminRequest{
		Username: "root", Password: "root-pass-001", Roles: []string{"operator"}, Audit: adminMeta(root),
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate username want AlreadyExists, got %v", err)
	}
	if _, err := d.svc.CreateAdmin(ctx, &adminv1.CreateAdminRequest{
		Username: "newuser", Password: "newuser-pass-1", Roles: []string{"unknown"}, Audit: adminMeta(root),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown role want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.CreateAdmin(ctx, &adminv1.CreateAdminRequest{
		Username: "newuser", Password: "short", Roles: []string{"operator"}, Audit: adminMeta(root),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short password want InvalidArgument, got %v", err)
	}
	rootToken, _ := loginAdmin(t, d, "root", "root-pass-001")
	if _, err := d.svc.ResetAdminPassword(ctx, &adminv1.ResetAdminPasswordRequest{
		AdminId: second.GetId(), Password: "reset-pass-001", Audit: adminMeta(root),
	}); err != nil {
		t.Fatalf("reset password: %v", err)
	}
	if _, err := d.svc.VerifyAdminSession(ctx, &adminv1.VerifyAdminSessionRequest{Token: rootToken}); err != nil {
		t.Fatalf("root session must remain valid: %v", err)
	}
	if _, err := d.svc.AdminLogin(ctx, &adminv1.AdminLoginRequest{Username: "root2", Password: "root2-pass-001"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("old password after reset want Unauthenticated, got %v", err)
	}
	loginAdmin(t, d, "root2", "reset-pass-001")

	// 角色列表返回内置权限点
	rolesReply, err := d.svc.ListAdminRoles(ctx, &adminv1.ListAdminRolesRequest{Audit: adminMeta(root)})
	if err != nil || len(rolesReply.GetRoles()) != len(builtinAdminRoles) {
		t.Fatalf("list roles = %+v err=%v", rolesReply, err)
	}
	// 审计记录真实操作人 ID
	var audits []model.AuditLog
	if err := d.db.Where("action IN ?", []string{"create_admin", "set_admin_status", "set_admin_roles", "reset_admin_password"}).Find(&audits).Error; err != nil {
		t.Fatalf("load rbac audits: %v", err)
	}
	for _, a := range audits {
		if a.OperatorID <= 0 || a.Operator == "" {
			t.Fatalf("rbac audit missing operator identity: %+v", a)
		}
	}
}
