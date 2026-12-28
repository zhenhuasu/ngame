package handler

import (
	"context"
	"encoding/csv"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/gateway/client"
	"ngame/pkg/config"
	"ngame/pkg/httpx"
)

// phaseBAdminClient 在既有 fakeAdminClient 基础上补齐阶段 B 会话、审批、订单、配置与导出 RPC。
type phaseBAdminClient struct {
	fakeAdminClient
	loginReply    *adminv1.AdminLoginReply
	loginReq      *adminv1.AdminLoginRequest
	loginErr      error
	logoutReq     *adminv1.AdminLogoutRequest
	meReq         *adminv1.GetAdminMeRequest
	meErr         error
	exportReq     *adminv1.AdminExportAuditLogsRequest
	exportStream  *fakeAuditStream
	exportErr     error
	shopRefundReq *adminv1.AdminRefundShopOrderRequest
	shopRefundRes *adminv1.AdminShopRefundResult
	payRefundReq  *adminv1.AdminRefundPaymentOrderRequest
	payRefundRes  *adminv1.AdminPaymentRefundResult
	publishReq    *adminv1.AdminPublishConfigRequest
	rollbackReq   *adminv1.AdminRollbackConfigRequest
	configRes     *adminv1.AdminConfigPublishResult
	approveReq    *adminv1.ApproveApprovalRequest
	approveRes    *adminv1.ApprovalInfo
}

func (f *phaseBAdminClient) AdminLogin(_ context.Context, req *adminv1.AdminLoginRequest, _ ...grpc.CallOption) (*adminv1.AdminLoginReply, error) {
	f.loginReq = req
	if f.loginErr != nil {
		return nil, f.loginErr
	}
	if f.loginReply != nil {
		return f.loginReply, nil
	}
	return &adminv1.AdminLoginReply{
		Token: "session-token-1", ExpiresAt: 1900000000,
		Profile: &adminv1.AdminProfile{
			Id: 7, Username: req.GetUsername(), DisplayName: "Alice", Status: "active",
			Roles: []string{"operator"}, Permissions: []string{"player:read", "order:read"},
		},
	}, nil
}

func (f *phaseBAdminClient) AdminLogout(_ context.Context, req *adminv1.AdminLogoutRequest, _ ...grpc.CallOption) (*adminv1.AdminLogoutReply, error) {
	f.logoutReq = req
	return &adminv1.AdminLogoutReply{Ok: true}, nil
}

func (f *phaseBAdminClient) GetAdminMe(_ context.Context, req *adminv1.GetAdminMeRequest, _ ...grpc.CallOption) (*adminv1.AdminProfile, error) {
	f.meReq = req
	if f.meErr != nil {
		return nil, f.meErr
	}
	return &adminv1.AdminProfile{
		Id: 7, Username: "alice", Status: "active",
		Roles: []string{"operator"}, Permissions: []string{"player:read"},
	}, nil
}

func (f *phaseBAdminClient) ExportAuditLogs(_ context.Context, req *adminv1.AdminExportAuditLogsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[adminv1.AdminAuditLogsChunk], error) {
	f.exportReq = req
	if f.exportErr != nil {
		return nil, f.exportErr
	}
	if f.exportStream != nil {
		return f.exportStream, nil
	}
	return &fakeAuditStream{}, nil
}

func (f *phaseBAdminClient) RefundShopOrder(_ context.Context, req *adminv1.AdminRefundShopOrderRequest, _ ...grpc.CallOption) (*adminv1.AdminShopRefundResult, error) {
	f.shopRefundReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.shopRefundRes != nil {
		return f.shopRefundRes, nil
	}
	return &adminv1.AdminShopRefundResult{
		ApprovalRequired: true, ApprovalId: "AP-shop-1", OrderId: req.GetOrderId(), BizId: req.GetBizId(),
	}, nil
}

func (f *phaseBAdminClient) RefundPaymentOrder(_ context.Context, req *adminv1.AdminRefundPaymentOrderRequest, _ ...grpc.CallOption) (*adminv1.AdminPaymentRefundResult, error) {
	f.payRefundReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.payRefundRes != nil {
		return f.payRefundRes, nil
	}
	return &adminv1.AdminPaymentRefundResult{
		ApprovalRequired: true, ApprovalId: "AP-pay-1", OrderId: req.GetOrderId(), BizId: req.GetBizId(),
	}, nil
}

func (f *phaseBAdminClient) PublishConfig(_ context.Context, req *adminv1.AdminPublishConfigRequest, _ ...grpc.CallOption) (*adminv1.AdminConfigPublishResult, error) {
	f.publishReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.configRes != nil {
		return f.configRes, nil
	}
	return &adminv1.AdminConfigPublishResult{
		Ok: true, ApprovalId: req.GetApprovalId(),
		Entry: &adminv1.AdminConfigEntry{
			ConfigType: req.GetConfigType(), ConfigKey: req.GetConfigKey(),
			Version: 2, ConfigJson: req.GetConfigJson(), UpdatedAt: 123,
		},
	}, nil
}

func (f *phaseBAdminClient) RollbackConfig(_ context.Context, req *adminv1.AdminRollbackConfigRequest, _ ...grpc.CallOption) (*adminv1.AdminConfigPublishResult, error) {
	f.rollbackReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.configRes != nil {
		return f.configRes, nil
	}
	return &adminv1.AdminConfigPublishResult{
		Ok: true, ApprovalId: req.GetApprovalId(),
		Entry: &adminv1.AdminConfigEntry{
			ConfigType: req.GetConfigType(), ConfigKey: req.GetConfigKey(),
			Version: 3, ConfigJson: `{"rolled_back":true}`, UpdatedAt: 456,
		},
	}, nil
}

func (f *phaseBAdminClient) ApproveApproval(_ context.Context, req *adminv1.ApproveApprovalRequest, _ ...grpc.CallOption) (*adminv1.ApprovalInfo, error) {
	f.approveReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.approveRes != nil {
		return f.approveRes, nil
	}
	return &adminv1.ApprovalInfo{
		Id: 2, ApprovalId: req.GetApprovalId(), Action: "shop_refund", Status: "approved",
		Approver: req.GetAudit().GetOperator(), ApproverId: req.GetAudit().GetOperatorId(),
		ApprovalComment: req.GetComment(),
	}, nil
}

// fakeAuditStream 模拟服务端流：按序返回预设 chunk，最后返回 finalErr 或 io.EOF。
type fakeAuditStream struct {
	chunks   []*adminv1.AdminAuditLogsChunk
	finalErr error
	idx      int
}

func (s *fakeAuditStream) Recv() (*adminv1.AdminAuditLogsChunk, error) {
	if s.idx < len(s.chunks) {
		chunk := s.chunks[s.idx]
		s.idx++
		return chunk, nil
	}
	if s.finalErr != nil {
		return nil, s.finalErr
	}
	return nil, io.EOF
}

func (s *fakeAuditStream) Header() (metadata.MD, error) { return nil, nil }
func (s *fakeAuditStream) Trailer() metadata.MD         { return nil }
func (s *fakeAuditStream) CloseSend() error             { return nil }
func (s *fakeAuditStream) Context() context.Context     { return context.Background() }
func (s *fakeAuditStream) SendMsg(any) error            { return nil }
func (s *fakeAuditStream) RecvMsg(any) error            { return nil }

// staticAdminEngine 构造带静态管理员上下文的测试引擎。
func staticAdminEngine(method, path string, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpx.ContextRequestID, "req-test-1")
		c.Set(httpx.ContextAdminID, int64(0))
		c.Set(httpx.ContextAdminUsername, "admin_token")
		c.Set(httpx.ContextAdminPermissions, []string{"*"})
		c.Set(httpx.ContextAdminStatic, true)
		c.Next()
	})
	r.Handle(method, path, handler)
	return r
}

// sessionAdminEngine 构造带会话管理员上下文的测试引擎。
func sessionAdminEngine(method, path string, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpx.ContextRequestID, "req-test-1")
		c.Set(httpx.ContextAdminID, int64(7))
		c.Set(httpx.ContextAdminUsername, "alice")
		c.Set(httpx.ContextAdminPermissions, []string{"player:read"})
		c.Set(httpx.ContextAdminStatic, false)
		c.Next()
	})
	r.Handle(method, path, handler)
	return r
}

// TestAdminAuthHandlers 验证登录、登出与当前管理员资料接口的公开/会话/静态行为。
func TestAdminAuthHandlers(t *testing.T) {
	adm := &phaseBAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())

	// 公开登录：参数透传 client_ip，响应含 token 与资料
	loginEngine := newHandlerTestEngine(h, http.MethodPost, "/admin/login", h.AdminLogin)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(`{"username":"alice","password":"pass-123"}`))
	req.Header.Set("Content-Type", "application/json")
	loginEngine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.loginReq.GetUsername() != "alice" || adm.loginReq.GetPassword() != "pass-123" || adm.loginReq.GetClientIp() == "" {
		t.Fatalf("login request = %+v", adm.loginReq)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["token"] != "session-token-1" || data["expires_at"] != float64(1900000000) {
		t.Fatalf("login response = %+v", data)
	}
	profile, _ := data["profile"].(map[string]any)
	if profile == nil || profile["username"] != "alice" || profile["id"] != float64(7) {
		t.Fatalf("login profile = %+v", data["profile"])
	}
	// 缺少必填字段不调用下游
	adm.loginReq = nil
	w = httptest.NewRecorder()
	loginEngine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(`{"username":"alice"}`)))
	if !strings.Contains(w.Body.String(), `"code":40000`) || adm.loginReq != nil {
		t.Fatalf("invalid login should fail without downstream call: body=%s req=%+v", w.Body.String(), adm.loginReq)
	}
	// 下游鉴权失败映射为 HTTP 401
	adm.loginErr = status.Error(codes.Unauthenticated, "invalid username or password")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(`{"username":"alice","password":"bad"}`))
	req.Header.Set("Content-Type", "application/json")
	loginEngine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40100`) {
		t.Fatalf("login failure status=%d body=%s", w.Code, w.Body.String())
	}
	adm.loginErr = nil

	// 静态 break-glass 登出与 /me 不调用下游
	staticLogout := staticAdminEngine(http.MethodPost, "/admin/logout", h.AdminLogout)
	w = httptest.NewRecorder()
	staticLogout.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/logout", nil))
	if w.Code != http.StatusOK || adm.logoutReq != nil {
		t.Fatalf("static logout status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.logoutReq)
	}
	staticMe := staticAdminEngine(http.MethodGet, "/admin/me", h.GetAdminMe)
	w = httptest.NewRecorder()
	staticMe.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/me", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("static me status=%d body=%s", w.Code, w.Body.String())
	}
	data = decodeData(t, w.Body.Bytes())
	if data["username"] != "admin_token" || data["id"] != float64(0) {
		t.Fatalf("static me body=%+v", data)
	}
	perms, _ := data["permissions"].([]any)
	if len(perms) != 1 || perms[0] != "*" {
		t.Fatalf("static me permissions=%+v", data["permissions"])
	}

	// 会话登出：读取 Authorization Bearer 透传下游并携带真实管理员审计身份
	sessionLogout := sessionAdminEngine(http.MethodPost, "/admin/logout", h.AdminLogout)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	req.Header.Set("Authorization", "Bearer session-token-9")
	sessionLogout.ServeHTTP(w, req)
	if w.Code != http.StatusOK || adm.logoutReq == nil || adm.logoutReq.GetToken() != "session-token-9" {
		t.Fatalf("session logout status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.logoutReq)
	}
	if adm.logoutReq.GetAudit().GetOperator() != "alice" || adm.logoutReq.GetAudit().GetOperatorId() != 7 {
		t.Fatalf("session logout audit = %+v", adm.logoutReq.GetAudit())
	}
	if strings.Contains(adm.logoutReq.GetAudit().String(), "session-token-9") {
		t.Fatalf("audit must not carry session token: %+v", adm.logoutReq.GetAudit())
	}
	// X-Admin-Session 兼容头；Authorization 优先
	adm.logoutReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	req.Header.Set("Authorization", "Bearer primary-token")
	req.Header.Set("X-Admin-Session", "fallback-token")
	sessionLogout.ServeHTTP(w, req)
	if adm.logoutReq == nil || adm.logoutReq.GetToken() != "primary-token" {
		t.Fatalf("authorization should take precedence: %+v", adm.logoutReq)
	}
	adm.logoutReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	req.Header.Set("X-Admin-Session", "fallback-token")
	sessionLogout.ServeHTTP(w, req)
	if adm.logoutReq == nil || adm.logoutReq.GetToken() != "fallback-token" {
		t.Fatalf("X-Admin-Session fallback = %+v", adm.logoutReq)
	}
	// 无 token 返回 401 且不调用下游
	adm.logoutReq = nil
	w = httptest.NewRecorder()
	sessionLogout.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/logout", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40100`) || adm.logoutReq != nil {
		t.Fatalf("logout without token status=%d body=%s", w.Code, w.Body.String())
	}

	// 会话 /me 透传 token
	sessionMe := sessionAdminEngine(http.MethodGet, "/admin/me", h.GetAdminMe)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/me", nil)
	req.Header.Set("Authorization", "Bearer session-token-9")
	sessionMe.ServeHTTP(w, req)
	if w.Code != http.StatusOK || adm.meReq == nil || adm.meReq.GetToken() != "session-token-9" {
		t.Fatalf("session me status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.meReq)
	}
	data = decodeData(t, w.Body.Bytes())
	if data["username"] != "alice" || data["roles"] == nil {
		t.Fatalf("session me body=%+v", data)
	}
	// 下游错误映射为 401
	adm.meErr = status.Error(codes.Unauthenticated, "invalid session")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/me", nil)
	req.Header.Set("Authorization", "Bearer expired")
	sessionMe.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40100`) {
		t.Fatalf("session me error status=%d body=%s", w.Code, w.Body.String())
	}
	// 未装配 admin 客户端返回 503 统一错误（静态分支除外）
	noAdmin := New(&client.Clients{}, config.RiskConfig{}, nil, zap.NewNop())
	nilEngine := sessionAdminEngine(http.MethodGet, "/admin/me", noAdmin.GetAdminMe)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/me", nil)
	req.Header.Set("Authorization", "Bearer any")
	nilEngine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":50000`) {
		// adminUnavailable 使用统一 JSON 错误且 HTTP 状态保持 200
		t.Fatalf("missing admin client status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestExportAdminAuditLogsCSV 验证 CSV 导出：公式注入转义、NUL 清理、流式 chunk 拼接与响应头。
func TestExportAdminAuditLogsCSV(t *testing.T) {
	adm := &phaseBAdminClient{
		exportStream: &fakeAuditStream{chunks: []*adminv1.AdminAuditLogsChunk{
			{Entries: []*adminv1.AuditLogEntry{{
				Id: 1, Action: "=CMD()", TargetType: "player", TargetId: 1001,
				Operator: "+evil", OperatorId: 9, ApprovalId: "AP1",
				ParamsJson: "-2+3", Result: "@result", ErrorMessage: "bad\x00cell",
				ClientIp: "10.0.0.1", RequestId: "req-1", CreatedAt: 1700000000,
			}}},
			{Entries: []*adminv1.AuditLogEntry{{
				Id: 2, Action: "grant_reward", TargetType: "player", TargetId: 1002,
				Operator: "alice", OperatorId: 7, ParamsJson: `{"gold":10}`,
				Result: "success", ClientIp: "10.0.0.2", RequestId: "req-2", CreatedAt: 1700000001,
			}}},
		}},
	}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs/export", h.ExportAdminAuditLogs)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/admin/audit-logs/export?action=grant_reward&target_type=player&target_id=1001&from=10&to=20&limit=50", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") ||
		!strings.Contains(cd, "audit_logs.csv") {
		t.Fatalf("content-disposition = %q", cd)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("x-content-type-options = %q", w.Header().Get("X-Content-Type-Options"))
	}
	if adm.exportReq == nil || adm.exportReq.GetAction() != "grant_reward" ||
		adm.exportReq.GetTargetType() != "player" || adm.exportReq.GetTargetId() != 1001 ||
		adm.exportReq.GetFrom() != 10 || adm.exportReq.GetTo() != 20 || adm.exportReq.GetLimit() != 50 {
		t.Fatalf("export request = %+v", adm.exportReq)
	}
	if adm.exportReq.GetAudit().GetOperator() != "admin_token" {
		t.Fatalf("export audit = %+v", adm.exportReq.GetAudit())
	}
	records, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v body=%s", err, w.Body.String())
	}
	if len(records) != 3 {
		t.Fatalf("csv rows = %d want 3: %s", len(records), w.Body.String())
	}
	wantHeader := []string{
		"id", "action", "target_type", "target_id", "operator", "operator_id",
		"approval_id", "params_json", "result", "error_message",
		"client_ip", "request_id", "created_at",
	}
	for i, h := range wantHeader {
		if records[0][i] != h {
			t.Fatalf("header[%d] = %q want %q", i, records[0][i], h)
		}
	}
	// 公式注入前缀加单引号，NUL 字符被清除
	wantRow1 := []string{
		"1", "'=CMD()", "player", "1001", "'+evil", "9", "AP1",
		"'-2+3", "'@result", "badcell", "10.0.0.1", "req-1", "1700000000",
	}
	for i, want := range wantRow1 {
		if records[1][i] != want {
			t.Fatalf("row1[%d] = %q want %q", i, records[1][i], want)
		}
	}
	wantRow2 := []string{
		"2", "grant_reward", "player", "1002", "alice", "7", "",
		`{"gold":10}`, "success", "", "10.0.0.2", "req-2", "1700000001",
	}
	for i, want := range wantRow2 {
		if records[2][i] != want {
			t.Fatalf("row2[%d] = %q want %q", i, records[2][i], want)
		}
	}
}

// TestExportAdminAuditLogsErrorPaths 验证首个 chunk 前出错仍返回统一 JSON，空流只输出表头，非法参数提前拒绝。
func TestExportAdminAuditLogsErrorPaths(t *testing.T) {
	t.Run("first chunk error returns json", func(t *testing.T) {
		adm := &phaseBAdminClient{
			exportStream: &fakeAuditStream{finalErr: status.Error(codes.PermissionDenied, "audit:export required")},
		}
		h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
		r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs/export", h.ExportAdminAuditLogs)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/audit-logs/export", nil))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40300`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/csv") {
			t.Fatalf("error response must not set csv content-type: %q", ct)
		}
		if cd := w.Header().Get("Content-Disposition"); cd != "" {
			t.Fatalf("error response must not set attachment header: %q", cd)
		}
		if !strings.Contains(w.Body.String(), `"code":40300`) {
			t.Fatalf("error body = %s", w.Body.String())
		}
	})

	t.Run("empty stream writes header only", func(t *testing.T) {
		adm := &phaseBAdminClient{exportStream: &fakeAuditStream{}}
		h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
		r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs/export", h.ExportAdminAuditLogs)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/audit-logs/export", nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") {
			t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
		}
		records, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
		if err != nil || len(records) != 1 || len(records[0]) != len(auditCSVHeader) {
			t.Fatalf("records=%v err=%v", records, err)
		}
	})

	t.Run("invalid query rejected before downstream", func(t *testing.T) {
		adm := &phaseBAdminClient{}
		h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
		r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs/export", h.ExportAdminAuditLogs)
		for _, q := range []string{"target_id=abc", "from=abc", "to=abc", "limit=abc"} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/audit-logs/export?"+q, nil))
			if !strings.Contains(w.Body.String(), `"code":40000`) || adm.exportReq != nil {
				t.Fatalf("query %s body=%s req=%+v", q, w.Body.String(), adm.exportReq)
			}
		}
	})

	t.Run("missing admin client returns unified error", func(t *testing.T) {
		h := New(&client.Clients{}, config.RiskConfig{}, nil, zap.NewNop())
		r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs/export", h.ExportAdminAuditLogs)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/audit-logs/export", nil))
		if !strings.Contains(w.Body.String(), `"code":50000`) || strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") {
			t.Fatalf("missing admin body=%s headers=%v", w.Body.String(), w.Header())
		}
	})
}

// TestCSVSafeCell 表驱动验证公式注入与 NUL 清理规则。
func TestCSVSafeCell(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"normal", "normal"},
		{"=1+1", "'=1+1"},
		{"+1", "'+1"},
		{"-1", "'-1"},
		{"@cmd", "'@cmd"},
		{"\tfoo", "'\tfoo"},
		{"\rfoo", "'\rfoo"},
		{"a\x00b", "ab"},
		{"=a\x00b", "'=ab"},
		{`{"gold":1}`, `{"gold":1}`},
		{"中文正常", "中文正常"},
	}
	for _, tc := range cases {
		if got := csvSafeCell(tc.in); got != tc.want {
			t.Fatalf("csvSafeCell(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
}

// TestPhaseBAdminOrderConfigApprovalHandlers 验证新增订单退款、配置发布/回滚与审批 handler 的参数透传与校验。
func TestPhaseBAdminOrderConfigApprovalHandlers(t *testing.T) {
	adm := &phaseBAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())

	// 商店退款：路径订单、body 字段、审计身份完整透传；响应投影审批字段
	shopRefund := sessionAdminEngine(http.MethodPost, "/admin/shop/orders/:order_id/refund", h.RefundAdminShopOrder)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/shop/orders/so-1/refund",
		strings.NewReader(`{"player_id":1001,"biz_id":"refund-so-1","reason":"fraud","approval_id":"AP1"}`))
	req.Header.Set("Content-Type", "application/json")
	shopRefund.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("shop refund status=%d body=%s", w.Code, w.Body.String())
	}
	sr := adm.shopRefundReq
	if sr == nil || sr.GetPlayerId() != 1001 || sr.GetOrderId() != "so-1" || sr.GetBizId() != "refund-so-1" ||
		sr.GetReason() != "fraud" || sr.GetApprovalId() != "AP1" ||
		sr.GetAudit().GetOperator() != "alice" || sr.GetAudit().GetOperatorId() != 7 {
		t.Fatalf("shop refund request = %+v", sr)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["approval_required"] != true || data["approval_id"] != "AP-shop-1" {
		t.Fatalf("shop refund response = %+v", data)
	}

	// 充值退款：缺少 biz_id 提前 400；合法请求透传
	payRefund := sessionAdminEngine(http.MethodPost, "/admin/payment/orders/:order_id/refund", h.RefundAdminPaymentOrder)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/payment/orders/po-1/refund",
		strings.NewReader(`{"reason":"chargeback"}`))
	req.Header.Set("Content-Type", "application/json")
	payRefund.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"code":40000`) || adm.payRefundReq != nil {
		t.Fatalf("missing biz_id should fail: body=%s req=%+v", w.Body.String(), adm.payRefundReq)
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/payment/orders/po-1/refund",
		strings.NewReader(`{"biz_id":"refund-po-1","reason":"chargeback"}`))
	req.Header.Set("Content-Type", "application/json")
	payRefund.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("payment refund status=%d body=%s", w.Code, w.Body.String())
	}
	pr := adm.payRefundReq
	if pr == nil || pr.GetOrderId() != "po-1" || pr.GetBizId() != "refund-po-1" || pr.GetReason() != "chargeback" ||
		pr.GetAudit().GetOperator() != "alice" || pr.GetAudit().GetOperatorId() != 7 {
		t.Fatalf("payment refund request = %+v", pr)
	}

	// 配置发布：路径类型/键与 body 字段透传，响应包含新版本 entry
	publish := sessionAdminEngine(http.MethodPost, "/admin/configs/:config_type/:config_key/publish", h.PublishAdminConfig)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/configs/item/1/publish",
		strings.NewReader(`{"config_json":"{\"item_id\":1}","expected_version":3,"reason":"调整","approval_id":"AP2"}`))
	req.Header.Set("Content-Type", "application/json")
	publish.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("publish status=%d body=%s", w.Code, w.Body.String())
	}
	pub := adm.publishReq
	if pub == nil || pub.GetConfigType() != "item" || pub.GetConfigKey() != "1" ||
		pub.GetConfigJson() != `{"item_id":1}` || pub.GetExpectedVersion() != 3 ||
		pub.GetReason() != "调整" || pub.GetApprovalId() != "AP2" ||
		pub.GetAudit().GetOperator() != "alice" {
		t.Fatalf("publish request = %+v", pub)
	}
	data = decodeData(t, w.Body.Bytes())
	if data["ok"] != true || data["approval_id"] != "AP2" {
		t.Fatalf("publish response = %+v", data)
	}
	entry, _ := data["entry"].(map[string]any)
	if entry == nil || entry["version"] != float64(2) || entry["config_key"] != "1" {
		t.Fatalf("publish entry = %+v", data["entry"])
	}
	// 配置 JSON 缺失提前 400
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/configs/item/1/publish",
		strings.NewReader(`{"expected_version":3}`))
	req.Header.Set("Content-Type", "application/json")
	adm.publishReq = nil
	publish.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"code":40000`) || adm.publishReq != nil {
		t.Fatalf("missing config_json should fail: body=%s req=%+v", w.Body.String(), adm.publishReq)
	}

	// 配置回滚：缺少 target_version（0）被 binding required 拒绝；合法请求透传
	rollback := sessionAdminEngine(http.MethodPost, "/admin/configs/:config_type/:config_key/rollback", h.RollbackAdminConfig)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/configs/item/1/rollback",
		strings.NewReader(`{"expected_version":4}`))
	req.Header.Set("Content-Type", "application/json")
	rollback.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"code":40000`) || adm.rollbackReq != nil {
		t.Fatalf("missing target_version should fail: body=%s req=%+v", w.Body.String(), adm.rollbackReq)
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/configs/item/1/rollback",
		strings.NewReader(`{"target_version":1,"expected_version":4,"reason":"回滚","approval_id":"AP3"}`))
	req.Header.Set("Content-Type", "application/json")
	rollback.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("rollback status=%d body=%s", w.Code, w.Body.String())
	}
	rb := adm.rollbackReq
	if rb == nil || rb.GetTargetVersion() != 1 || rb.GetExpectedVersion() != 4 ||
		rb.GetReason() != "回滚" || rb.GetApprovalId() != "AP3" {
		t.Fatalf("rollback request = %+v", rb)
	}
	data = decodeData(t, w.Body.Bytes())
	entry, _ = data["entry"].(map[string]any)
	if entry == nil || entry["version"] != float64(3) {
		t.Fatalf("rollback response = %+v", data)
	}

	// 审批批准：允许空 body，默认 comment 为空；透传会话身份
	approve := sessionAdminEngine(http.MethodPost, "/admin/approvals/:approval_id/approve", h.ApproveAdminApproval)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/approvals/AP-shop-1/approve", nil)
	approve.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", w.Code, w.Body.String())
	}
	ap := adm.approveReq
	if ap == nil || ap.GetApprovalId() != "AP-shop-1" || ap.GetComment() != "" ||
		ap.GetAudit().GetOperator() != "alice" || ap.GetAudit().GetOperatorId() != 7 {
		t.Fatalf("approve request = %+v", ap)
	}
	data = decodeData(t, w.Body.Bytes())
	if data["approval_id"] != "AP-shop-1" || data["status"] != "approved" || data["approver"] != "alice" {
		t.Fatalf("approve response = %+v", data)
	}
	// 审批权限不足由下游返回 PermissionDenied 映射为 403
	adm.err = status.Error(codes.PermissionDenied, "permission approval:review required")
	adm.approveReq = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/approvals/AP-shop-1/approve", strings.NewReader(`{"comment":"ok"}`))
	req.Header.Set("Content-Type", "application/json")
	approve.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40300`) {
		t.Fatalf("approve denied status=%d body=%s", w.Code, w.Body.String())
	}
}
