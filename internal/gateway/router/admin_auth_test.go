package router

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/handler"
	"ngame/pkg/config"
	"ngame/pkg/httpx"
)

// authTestAdminClient 模拟 admin 服务会话校验与基础管理接口，供路由认证/权限/限流测试使用。
type authTestAdminClient struct {
	adminv1.AdminClient
	verifyReq     *adminv1.VerifyAdminSessionRequest
	verifyCalls   int
	verifyProfile *adminv1.AdminProfile
	verifyErr     error
	// profiles 按 token 返回资料，未命中时回退 verifyProfile。
	profiles   map[string]*adminv1.AdminProfile
	nilProfile bool
	loginReq   *adminv1.AdminLoginRequest
	listReq    *adminv1.ListAuditLogsRequest
	adminReq   *adminv1.ListAdminsRequest
}

func (f *authTestAdminClient) VerifyAdminSession(_ context.Context, req *adminv1.VerifyAdminSessionRequest, _ ...grpc.CallOption) (*adminv1.AdminProfile, error) {
	f.verifyReq = req
	f.verifyCalls++
	if f.verifyErr != nil {
		return nil, f.verifyErr
	}
	if p, ok := f.profiles[req.GetToken()]; ok {
		return p, nil
	}
	if f.nilProfile {
		return nil, nil
	}
	if f.verifyProfile != nil {
		return f.verifyProfile, nil
	}
	return &adminv1.AdminProfile{Id: 42, Username: "alice", Status: "active", Permissions: []string{"audit:read"}}, nil
}

func (f *authTestAdminClient) GetAdminMe(_ context.Context, req *adminv1.GetAdminMeRequest, _ ...grpc.CallOption) (*adminv1.AdminProfile, error) {
	if p, ok := f.profiles[req.GetToken()]; ok {
		return p, nil
	}
	if f.verifyProfile != nil {
		return f.verifyProfile, nil
	}
	return &adminv1.AdminProfile{Id: 42, Username: "alice", Status: "active", Permissions: []string{"audit:read"}}, nil
}

func (f *authTestAdminClient) AdminLogin(_ context.Context, req *adminv1.AdminLoginRequest, _ ...grpc.CallOption) (*adminv1.AdminLoginReply, error) {
	f.loginReq = req
	if req.GetPassword() == "bad-pass" {
		return nil, status.Error(codes.Unauthenticated, "invalid username or password")
	}
	return &adminv1.AdminLoginReply{
		Token: "login-token-1", ExpiresAt: 1900000000,
		Profile: &adminv1.AdminProfile{
			Id: 7, Username: req.GetUsername(), Status: "active",
			Roles: []string{"operator"}, Permissions: []string{"audit:read"},
		},
	}, nil
}

func (f *authTestAdminClient) ListAuditLogs(_ context.Context, req *adminv1.ListAuditLogsRequest, _ ...grpc.CallOption) (*adminv1.ListAuditLogsReply, error) {
	f.listReq = req
	return &adminv1.ListAuditLogsReply{Entries: []*adminv1.AuditLogEntry{{Id: 1, Action: "grant_reward"}}}, nil
}

func (f *authTestAdminClient) ListAdmins(_ context.Context, req *adminv1.ListAdminsRequest, _ ...grpc.CallOption) (*adminv1.ListAdminsReply, error) {
	f.adminReq = req
	return &adminv1.ListAdminsReply{Admins: []*adminv1.AdminProfile{{Id: 1, Username: "root"}}}, nil
}

// newAdminAuthTestEngine 组装仅用于验证 adminAuth 与 requirePerm 的测试路由，
// 返回注入到上下文的管理员身份字段。
func newAdminAuthTestEngine(static string, adm adminv1.AdminClient, requiredPerm string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(httpx.RequestID())
	g := r.Group("/admin")
	g.Use(adminAuth(static, adm))
	handlerFn := func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"code":        0,
			"id":          httpx.AdminID(c),
			"username":    httpx.AdminUsername(c),
			"permissions": httpx.AdminPermissions(c),
			"static":      httpx.IsAdminStatic(c),
			"key":         httpx.AdminKey(c),
		})
	}
	if requiredPerm == "" {
		g.GET("/who", handlerFn)
	} else {
		g.GET("/who", requirePerm(requiredPerm), handlerFn)
	}
	return r
}

// decodeWho 解析测试路由返回的身份上下文。
func decodeWho(t *testing.T, body []byte) struct {
	Code        int      `json:"code"`
	ID          int64    `json:"id"`
	Username    string   `json:"username"`
	Permissions []string `json:"permissions"`
	Static      bool     `json:"static"`
	Key         string   `json:"key"`
} {
	t.Helper()
	var out struct {
		Code        int      `json:"code"`
		ID          int64    `json:"id"`
		Username    string   `json:"username"`
		Permissions []string `json:"permissions"`
		Static      bool     `json:"static"`
		Key         string   `json:"key"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode who response: %v body=%s", err, string(body))
	}
	return out
}

// TestAdminAuthStaticTokenBreakGlass 验证静态 X-Admin-Token break-glass 放行与错误静态 token 不回退会话。
func TestAdminAuthStaticTokenBreakGlass(t *testing.T) {
	adm := &authTestAdminClient{
		verifyProfile: &adminv1.AdminProfile{Id: 42, Username: "alice", Status: "active", Permissions: []string{"*"}},
	}
	engine := newAdminAuthTestEngine("static-secret", adm, "")

	// 正确静态 token：注入 admin_token/ID=0/全权限/静态标记，且不调用会话校验
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("X-Admin-Token", "static-secret")
	req.Header.Set("Authorization", "Bearer session-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("static auth status=%d body=%s", w.Code, w.Body.String())
	}
	who := decodeWho(t, w.Body.Bytes())
	if who.ID != 0 || who.Username != "admin_token" || !who.Static || who.Key != "static:admin_token" ||
		len(who.Permissions) != 1 || who.Permissions[0] != "*" {
		t.Fatalf("static context = %+v", who)
	}
	if adm.verifyCalls != 0 {
		t.Fatalf("static token must not call VerifyAdminSession, calls=%d", adm.verifyCalls)
	}

	// 错误静态 token 即使同时携带合法会话也不回退
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("X-Admin-Token", "wrong-static")
	req.Header.Set("Authorization", "Bearer session-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || adm.verifyCalls != 0 {
		t.Fatalf("wrong static status=%d calls=%d body=%s", w.Code, adm.verifyCalls, w.Body.String())
	}

	// 未配置静态 token 时提交 X-Admin-Token 也拒绝
	noStatic := newAdminAuthTestEngine("", adm, "")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("X-Admin-Token", "static-secret")
	noStatic.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || adm.verifyCalls != 0 {
		t.Fatalf("unconfigured static status=%d calls=%d body=%s", w.Code, adm.verifyCalls, w.Body.String())
	}

	// 无任何凭据 401
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/who", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no auth status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestAdminAuthSessionTokenAndPermission 验证会话 token 认证、安全限流 key 与权限点判定。
func TestAdminAuthSessionTokenAndPermission(t *testing.T) {
	token := "session-token-123"
	adm := &authTestAdminClient{
		verifyProfile: &adminv1.AdminProfile{
			Id: 42, Username: "alice", Status: "active",
			Permissions: []string{"audit:read"},
		},
	}
	engine := newAdminAuthTestEngine("static-secret", adm, "")
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("session auth status=%d body=%s", w.Code, w.Body.String())
	}
	who := decodeWho(t, w.Body.Bytes())
	if adm.verifyReq == nil || adm.verifyReq.GetToken() != token {
		t.Fatalf("verify request = %+v", adm.verifyReq)
	}
	wantHash := sha256.Sum256([]byte(token))
	wantKey := fmt.Sprintf("42:%x", wantHash[:8])
	if who.ID != 42 || who.Username != "alice" || who.Static || who.Key != wantKey {
		t.Fatalf("session context = %+v want key=%s", who, wantKey)
	}
	if strings.Contains(who.Key, token) {
		t.Fatalf("admin key must not contain plaintext token: %q", who.Key)
	}

	// X-Admin-Session 兼容头同样可认证，且优先使用 Authorization
	adm.verifyReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("X-Admin-Session", "header-token-9")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || adm.verifyReq.GetToken() != "header-token-9" {
		t.Fatalf("X-Admin-Session auth status=%d req=%+v", w.Code, adm.verifyReq)
	}
	adm.verifyReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("Authorization", "Bearer primary-token")
	req.Header.Set("X-Admin-Session", "fallback-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || adm.verifyReq.GetToken() != "primary-token" {
		t.Fatalf("Authorization precedence req=%+v", adm.verifyReq)
	}

	// 权限点：具备 audit:read 放行，缺少 audit:export 返回 403
	readEngine := newAdminAuthTestEngine("", adm, "audit:read")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	readEngine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("requirePerm audit:read status=%d body=%s", w.Code, w.Body.String())
	}
	exportEngine := newAdminAuthTestEngine("", adm, "audit:export")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	exportEngine.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":40300`) {
		t.Fatalf("requirePerm missing status=%d body=%s", w.Code, w.Body.String())
	}

	// 通配权限 "*" 可访问任意权限点；静态 token 直接放行不依赖权限列表
	adm.verifyProfile.Permissions = []string{"*"}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	exportEngine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("wildcard permission status=%d body=%s", w.Code, w.Body.String())
	}
	staticExport := newAdminAuthTestEngine("static-secret", adm, "audit:export")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/who", nil)
	req.Header.Set("X-Admin-Token", "static-secret")
	staticExport.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("static requirePerm status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestAdminAuthSessionErrorMapping 验证会话校验失败时的 HTTP 状态与异常资料拒绝。
func TestAdminAuthSessionErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		client     adminv1.AdminClient
		profile    *adminv1.AdminProfile
		err        error
		wantStatus int
	}{
		{name: "unauthenticated", profile: &adminv1.AdminProfile{Id: 1, Status: "active"}, err: status.Error(codes.Unauthenticated, "invalid session"), wantStatus: http.StatusUnauthorized},
		{name: "invalid argument", profile: &adminv1.AdminProfile{Id: 1, Status: "active"}, err: status.Error(codes.InvalidArgument, "bad token"), wantStatus: http.StatusUnauthorized},
		{name: "permission denied", profile: &adminv1.AdminProfile{Id: 1, Status: "active"}, err: status.Error(codes.PermissionDenied, "denied"), wantStatus: http.StatusForbidden},
		{name: "unavailable", profile: &adminv1.AdminProfile{Id: 1, Status: "active"}, err: status.Error(codes.Unavailable, "down"), wantStatus: http.StatusServiceUnavailable},
		{name: "generic error", profile: &adminv1.AdminProfile{Id: 1, Status: "active"}, err: context.DeadlineExceeded, wantStatus: http.StatusServiceUnavailable},
		{name: "nil profile", profile: nil, wantStatus: http.StatusUnauthorized},
		{name: "zero id profile", profile: &adminv1.AdminProfile{Id: 0, Status: "active"}, wantStatus: http.StatusUnauthorized},
		{name: "disabled profile", profile: &adminv1.AdminProfile{Id: 5, Status: "disabled"}, wantStatus: http.StatusUnauthorized},
		{name: "missing client", client: nil, wantStatus: http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var adm *authTestAdminClient
			var adminClient adminv1.AdminClient
			if tc.name == "missing client" {
				adminClient = nil
			} else {
				adm = &authTestAdminClient{verifyProfile: tc.profile, verifyErr: tc.err, nilProfile: tc.name == "nil profile"}
				adminClient = adm
			}
			engine := newAdminAuthTestEngine("", adminClient, "")
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/admin/who", nil)
			req.Header.Set("Authorization", "Bearer any-token")
			engine.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if adm != nil && adm.verifyCalls != 1 {
				t.Fatalf("verify calls=%d want 1", adm.verifyCalls)
			}
		})
	}
}

// TestPhaseBAdminRoutesRegisteredAndAuth 验证阶段 B 新增管理路由注册、公开登录与旧静态 token 兼容。
func TestPhaseBAdminRoutesRegisteredAndAuth(t *testing.T) {
	cfg := &config.Config{Risk: config.RiskConfig{AdminToken: "static-secret"}}
	adm := &authTestAdminClient{}
	h := handler.New(&client.Clients{Admin: adm}, cfg.Risk, nil, zap.NewNop())
	engine := New(h, cfg, zap.NewNop(), nil, nil)

	protected := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/admin/logout"},
		{http.MethodGet, "/api/v1/admin/me"},
		{http.MethodGet, "/api/v1/admin/admins"},
		{http.MethodPost, "/api/v1/admin/admins"},
		{http.MethodPost, "/api/v1/admin/admins/1/status"},
		{http.MethodPost, "/api/v1/admin/admins/1/roles"},
		{http.MethodPost, "/api/v1/admin/admins/1/reset-password"},
		{http.MethodGet, "/api/v1/admin/roles"},
		{http.MethodGet, "/api/v1/admin/approvals"},
		{http.MethodGet, "/api/v1/admin/approvals/AP1"},
		{http.MethodPost, "/api/v1/admin/approvals/AP1/approve"},
		{http.MethodPost, "/api/v1/admin/approvals/AP1/reject"},
		{http.MethodPost, "/api/v1/admin/approvals/AP1/cancel"},
		{http.MethodGet, "/api/v1/admin/shop/orders/so-1"},
		{http.MethodPost, "/api/v1/admin/shop/orders/so-1/close"},
		{http.MethodPost, "/api/v1/admin/shop/orders/so-1/refund"},
		{http.MethodGet, "/api/v1/admin/payment/orders/po-1"},
		{http.MethodPost, "/api/v1/admin/payment/orders/po-1/close"},
		{http.MethodPost, "/api/v1/admin/payment/orders/po-1/refund"},
		{http.MethodGet, "/api/v1/admin/refunds"},
		{http.MethodGet, "/api/v1/admin/configs"},
		{http.MethodGet, "/api/v1/admin/configs/item/1"},
		{http.MethodGet, "/api/v1/admin/configs/item/1/versions"},
		{http.MethodPost, "/api/v1/admin/configs/item/1/publish"},
		{http.MethodPost, "/api/v1/admin/configs/item/1/rollback"},
		{http.MethodGet, "/api/v1/admin/audit-logs/export"},
	}
	for _, tc := range protected {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code == http.StatusNotFound {
			t.Fatalf("%s %s not registered: body=%s", tc.method, tc.path, w.Body.String())
		}
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth status=%d want 401 body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 公开登录接口不需要认证：空 body 返回业务参数错误，合法凭据返回 token 与会话资料
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/login", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("login without body status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/login",
		strings.NewReader(`{"username":"alice","password":"good-pass"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "login-token-1") {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.loginReq == nil || adm.loginReq.GetUsername() != "alice" || adm.loginReq.GetPassword() != "good-pass" ||
		adm.loginReq.GetClientIp() == "" {
		t.Fatalf("login request = %+v", adm.loginReq)
	}
	// 登录失败返回业务鉴权错误码
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/login",
		strings.NewReader(`{"username":"alice","password":"bad-pass"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40100`) {
		t.Fatalf("login failure status=%d body=%s", w.Code, w.Body.String())
	}

	// 静态 token 兼容：/admin/me 返回合成资料；/admin/audit-logs 透传真实审计身份与权限放行
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/me", nil)
	req.Header.Set("X-Admin-Token", "static-secret")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "admin_token") {
		t.Fatalf("static me status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-logs?limit=10", nil)
	req.Header.Set("X-Admin-Token", "static-secret")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("static audit logs status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.listReq == nil || adm.listReq.GetLimit() != 10 || adm.listReq.GetAudit().GetOperator() != "admin_token" ||
		adm.listReq.GetAudit().GetOperatorId() != 0 {
		t.Fatalf("static audit request = %+v", adm.listReq)
	}

	// 会话 token 路由级权限：具备 audit:read 可查审计但访问 rbac:manage 路由 403
	adm.profiles = map[string]*adminv1.AdminProfile{
		"support-token": {
			Id: 8, Username: "support1", Status: "active",
			Permissions: []string{"audit:read"},
		},
		"root-token": {
			Id: 1, Username: "root", Status: "active",
			Permissions: []string{"*"},
		},
	}
	adm.listReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-logs", nil)
	req.Header.Set("Authorization", "Bearer support-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("support audit logs status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.listReq.GetAudit().GetOperator() != "support1" || adm.listReq.GetAudit().GetOperatorId() != 8 {
		t.Fatalf("session audit identity = %+v", adm.listReq.GetAudit())
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/admin-token/should-not-matter", nil)
	req.Header.Set("Authorization", "Bearer support-token")
	engine.ServeHTTP(w, req)
	// 未注册路径为 404，不涉及权限
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown path status=%d", w.Code)
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/admins", nil)
	req.Header.Set("Authorization", "Bearer support-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "rbac:manage") {
		t.Fatalf("support list admins status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/configs/item/1/publish", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer support-token")
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "config:write") {
		t.Fatalf("support publish config status=%d body=%s", w.Code, w.Body.String())
	}
	// 通配权限会话可访问管理端路由
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/admins", nil)
	req.Header.Set("Authorization", "Bearer root-token")
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("root list admins status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.adminReq == nil || adm.adminReq.GetAudit().GetOperator() != "root" || adm.adminReq.GetAudit().GetOperatorId() != 1 {
		t.Fatalf("root list admins request = %+v", adm.adminReq)
	}
}

// TestAdminDimensionRateLimitBySafeKey 验证 admin 维度限流挂载在认证之后并按安全 key 隔离配额。
func TestAdminDimensionRateLimitBySafeKey(t *testing.T) {
	cfg := &config.Config{
		Risk: config.RiskConfig{AdminToken: "static-secret"},
		RateLimit: config.RateLimitConfig{
			Enabled: true, Mode: "local",
			Rules: []config.RateLimitRule{{
				PathPrefix: "/api/v1/admin", Dimension: "admin", Limit: 1, WindowSeconds: 60,
			}},
		},
	}
	adm := &authTestAdminClient{
		profiles: map[string]*adminv1.AdminProfile{
			"token-a":  {Id: 11, Username: "a", Status: "active", Permissions: []string{"audit:read"}},
			"token-a2": {Id: 11, Username: "a", Status: "active", Permissions: []string{"audit:read"}},
			"token-b":  {Id: 12, Username: "b", Status: "active", Permissions: []string{"audit:read"}},
		},
	}
	h := handler.New(&client.Clients{Admin: adm}, cfg.Risk, nil, zap.NewNop())
	engine := New(h, cfg, zap.NewNop(), nil, nil)

	callMe := func(headerKey, headerVal string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/me", nil)
		req.Header.Set(headerKey, headerVal)
		engine.ServeHTTP(w, req)
		return w.Code
	}
	// 静态 token 配额：第二次立即触发 429
	if code := callMe("X-Admin-Token", "static-secret"); code != http.StatusOK {
		t.Fatalf("static first status=%d", code)
	}
	if code := callMe("X-Admin-Token", "static-secret"); code != http.StatusTooManyRequests {
		t.Fatalf("static second status=%d want 429", code)
	}
	// 会话管理员 11 首次放行，第二次 429
	if code := callMe("Authorization", "Bearer token-a"); code != http.StatusOK {
		t.Fatalf("token-a first status=%d", code)
	}
	if code := callMe("Authorization", "Bearer token-a"); code != http.StatusTooManyRequests {
		t.Fatalf("token-a second status=%d want 429", code)
	}
	// 同一管理员不同 token 哈希前缀不同（key 隔离），首次仍放行
	if code := callMe("Authorization", "Bearer token-a2"); code != http.StatusOK {
		t.Fatalf("token-a2 status=%d body should use distinct key", code)
	}
	// 不同管理员 ID 配额独立
	if code := callMe("Authorization", "Bearer token-b"); code != http.StatusOK {
		t.Fatalf("token-b status=%d want 200", code)
	}
	if code := callMe("Authorization", "Bearer token-b"); code != http.StatusTooManyRequests {
		t.Fatalf("token-b second status=%d want 429", code)
	}
	// 认证失败请求在认证阶段即被拒绝，不应消耗/触发管理员限流
	if code := callMe("Authorization", "Bearer token-a"); code != http.StatusTooManyRequests {
		t.Fatalf("token-a should remain limited status=%d", code)
	}
}
