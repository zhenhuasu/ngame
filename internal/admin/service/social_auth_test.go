package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
)

// TestSocialPermissionSeedsAndAuthorizeAdmin 验证社交权限点种子、角色最小权限与内部服务二次鉴权接口。
func TestSocialPermissionSeedsAndAuthorizeAdmin(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "root", "root-pass-001"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, root := loginAdmin(t, d, "root", "root-pass-001")

	// 种子权限：admin/operator 具备读写，reviewer/support/ops 仅读，super_admin 通配
	roles, err := d.svc.ListAdminRoles(ctx, &adminv1.ListAdminRolesRequest{Audit: adminMeta(root)})
	if err != nil {
		t.Fatalf("list roles: %v", err)
	}
	rolePerms := map[string]map[string]bool{}
	for _, r := range roles.GetRoles() {
		rolePerms[r.GetCode()] = map[string]bool{}
		for _, p := range r.GetPermissions() {
			rolePerms[r.GetCode()][p] = true
		}
	}
	for _, code := range []string{"super_admin", "admin", "operator"} {
		if code == "super_admin" {
			if !rolePerms[code][permAll] {
				t.Fatalf("%s missing wildcard permission: %+v", code, rolePerms[code])
			}
			continue
		}
		if !rolePerms[code][permSocialRead] || !rolePerms[code][permSocialWrite] {
			t.Fatalf("%s should have social read/write: %+v", code, rolePerms[code])
		}
	}
	for _, code := range []string{"reviewer", "support", "ops"} {
		if !rolePerms[code][permSocialRead] || rolePerms[code][permSocialWrite] {
			t.Fatalf("%s should have social read only: %+v", code, rolePerms[code])
		}
	}

	operator := createAdminWithRole(t, d, root, "operator1", "operator-pass-1", "operator")
	reviewer := createAdminWithRole(t, d, root, "reviewer1", "reviewer-pass-1", "reviewer")

	// 静态 break-glass / 内部调用（operator_id<=0）直接放行
	reply, err := d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{OperatorId: 0, Operator: "admin_token", Permission: "social:write"})
	if err != nil || !reply.GetOk() {
		t.Fatalf("break-glass authorize unexpected: %+v err=%v", reply, err)
	}
	// 会话管理员必须提供权限点
	if _, err := d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operator.GetId(), Operator: operator.GetUsername(),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty permission want InvalidArgument, got %v", err)
	}
	// 有权限通过
	reply, err = d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operator.GetId(), Operator: operator.GetUsername(), Permission: "social:write",
	})
	if err != nil || !reply.GetOk() {
		t.Fatalf("operator social:write authorize unexpected: %+v err=%v", reply, err)
	}
	// 无写权限返回 ok=false（由调用方映射为 PermissionDenied）
	reply, err = d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: reviewer.GetId(), Operator: reviewer.GetUsername(), Permission: "social:write",
	})
	if err != nil || reply.GetOk() {
		t.Fatalf("reviewer social:write should be denied with ok=false: %+v err=%v", reply, err)
	}
	reply, err = d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: reviewer.GetId(), Operator: reviewer.GetUsername(), Permission: "social:read",
	})
	if err != nil || !reply.GetOk() {
		t.Fatalf("reviewer social:read authorize unexpected: %+v err=%v", reply, err)
	}
	// 伪造用户名/未知管理员 ID 返回 Unauthenticated，防止绕过网关伪造身份
	if _, err := d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operator.GetId(), Operator: "someone-else", Permission: "social:read",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("identity mismatch want Unauthenticated, got %v", err)
	}
	if _, err := d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: 999999, Operator: "ghost", Permission: "social:read",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unknown admin want Unauthenticated, got %v", err)
	}
	// 禁用管理员后二次鉴权立即失效
	if _, err := d.svc.SetAdminStatus(ctx, &adminv1.SetAdminStatusRequest{
		AdminId: operator.GetId(), Status: "disabled", Audit: adminMeta(root),
	}); err != nil {
		t.Fatalf("disable operator: %v", err)
	}
	if _, err := d.svc.AuthorizeAdmin(ctx, &adminv1.AuthorizeAdminRequest{
		OperatorId: operator.GetId(), Operator: operator.GetUsername(), Permission: "social:read",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("disabled admin authorize want Unauthenticated, got %v", err)
	}
}
