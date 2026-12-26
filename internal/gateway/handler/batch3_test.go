package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	accountv1 "ngame/api/gen/go/account/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/session"
	"ngame/pkg/auth"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// fakeAccountClient 记录 Logout/BindAccount 请求并返回预设结果。
type fakeAccountClient struct {
	accountv1.AccountClient
	lastLogout *accountv1.LogoutRequest
	lastBind   *accountv1.BindAccountRequest
	session    *accountv1.SessionInfo
	calls      int
}

func (f *fakeAccountClient) Logout(_ context.Context, req *accountv1.LogoutRequest, _ ...grpc.CallOption) (*accountv1.LogoutReply, error) {
	f.lastLogout = req
	return &accountv1.LogoutReply{Ok: true, SessionVersion: 4}, nil
}

func (f *fakeAccountClient) BindAccount(_ context.Context, req *accountv1.BindAccountRequest, _ ...grpc.CallOption) (*accountv1.BindAccountReply, error) {
	f.lastBind = req
	return &accountv1.BindAccountReply{PlayerId: req.GetPlayerId(), Username: req.GetUsername()}, nil
}

func (f *fakeAccountClient) GetSession(_ context.Context, _ *accountv1.GetSessionRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	f.calls++
	if f.session != nil {
		return f.session, nil
	}
	return &accountv1.SessionInfo{SessionVersion: 3, Status: 0, Exists: true}, nil
}

// fakeMailClient 返回固定创建结果，用于验证管理端审计日志与参数透传。
type fakeMailClient struct {
	mailv1.MailClient
	lastGlobal *mailv1.CreateGlobalMailRequest
}

func (f *fakeMailClient) CreateGlobalMail(_ context.Context, req *mailv1.CreateGlobalMailRequest, _ ...grpc.CallOption) (*mailv1.CreateGlobalMailReply, error) {
	f.lastGlobal = req
	return &mailv1.CreateGlobalMailReply{Id: 1001}, nil
}

// fakePlayerClient 记录 UpdateProfile 请求并回显字段。
type fakePlayerClient struct {
	playerv1.PlayerClient
	lastUpdate *playerv1.UpdateProfileRequest
}

func (f *fakePlayerClient) UpdateProfile(_ context.Context, req *playerv1.UpdateProfileRequest, _ ...grpc.CallOption) (*playerv1.PlayerProfile, error) {
	f.lastUpdate = req
	return &playerv1.PlayerProfile{
		PlayerId: req.GetPlayerId(),
		Nickname: "勇者小明",
		Avatar:   req.GetAvatar(),
	}, nil
}

func newHandlerTestEngine(h *Handlers, method, path string, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpx.ContextPlayerID, int64(42))
		c.Set(httpx.ContextRequestID, "req-test-1")
		c.Next()
	})
	r.Handle(method, path, handler)
	return r
}

// TestLogoutInvalidatesSessionCache 验证登出 handler 转发 player_id 并清理当前实例会话缓存，
// 后续旧 token 校验必须回源 account 而不会命中登出前缓存的旧版本。
func TestLogoutInvalidatesSessionCache(t *testing.T) {
	acc := &fakeAccountClient{}
	validator := session.NewValidator(acc, nil, config.JWTConfig{
		SessionLocalTTLSeconds: 5,
		SessionRedisTTLSeconds: 30,
	}, zap.NewNop())
	ctx := context.Background()
	// 预热本地缓存（账号版本 3），确保后续校验在无失效时会命中缓存。
	if err := validator.Validate(ctx, &auth.Claims{PlayerID: 42, SessionVersion: 3}); err != nil {
		t.Fatalf("warmup validate: %v", err)
	}
	if acc.calls != 1 {
		t.Fatalf("warmup calls=%d want 1", acc.calls)
	}
	h := New(&client.Clients{Account: acc}, config.RiskConfig{}, validator, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodPost, "/logout", h.Logout)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("logout status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Ok             bool  `json:"ok"`
			SessionVersion int64 `json:"session_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != 0 || !resp.Data.Ok || resp.Data.SessionVersion != 4 {
		t.Fatalf("logout reply unexpected: body=%s err=%v", w.Body.String(), err)
	}
	if acc.lastLogout == nil || acc.lastLogout.GetPlayerId() != 42 {
		t.Fatalf("logout player_id not forwarded: %+v", acc.lastLogout)
	}
	// 缓存被清理后校验回源到 account，旧版本 3 与新版本（默认 3）关系由伪造的 account 返回决定。
	acc.session = &accountv1.SessionInfo{SessionVersion: 4, Status: 0, Exists: true}
	if err := validator.Validate(ctx, &auth.Claims{PlayerID: 42, SessionVersion: 3}); err == nil {
		t.Fatal("old token version should be rejected after logout invalidation")
	}
	if acc.calls != 2 {
		t.Fatalf("session cache not invalidated, calls=%d want 2", acc.calls)
	}
}

// TestBindAccountHandler 验证绑定接口只透传 JWT 玩家 ID 与 body 字段。
func TestBindAccountHandler(t *testing.T) {
	acc := &fakeAccountClient{}
	h := New(&client.Clients{Account: acc}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodPost, "/bind", h.BindAccount)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/bind", strings.NewReader(`{"username":"smoke_bind","password":"secret1"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"username":"smoke_bind"`) {
		t.Fatalf("bind response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if acc.lastBind == nil || acc.lastBind.GetPlayerId() != 42 || acc.lastBind.GetUsername() != "smoke_bind" || acc.lastBind.GetPassword() != "secret1" {
		t.Fatalf("bind request unexpected: %+v", acc.lastBind)
	}
}

// TestUpdateProfileHandlerPartialFields 验证 PATCH 资料只把 JSON 中出现的字段标记为 has_*，
// 以便区分“未传”与“传空串清空头像”。
func TestUpdateProfileHandlerPartialFields(t *testing.T) {
	player := &fakePlayerClient{}
	h := New(&client.Clients{Player: player}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodPatch, "/profile", h.UpdateProfile)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/profile", bytes.NewBufferString(`{"avatar":""}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update profile status=%d body=%s", w.Code, w.Body.String())
	}
	if player.lastUpdate == nil || player.lastUpdate.GetPlayerId() != 42 ||
		player.lastUpdate.GetHasNickname() || !player.lastUpdate.GetHasAvatar() || player.lastUpdate.GetAvatar() != "" {
		t.Fatalf("update profile request unexpected: %+v", player.lastUpdate)
	}
	// 未传任何字段应返回参数错误。
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/profile", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != errcode.InvalidArgument {
		t.Fatalf("empty profile update should fail with invalid argument: body=%s err=%v", w.Body.String(), err)
	}
}

// TestCreateGlobalMailAuditLog 验证管理端创建全服邮件输出结构化审计日志且不包含 token 明文。
func TestCreateGlobalMailAuditLog(t *testing.T) {
	mail := &fakeMailClient{}
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	h := New(&client.Clients{Mail: mail}, config.RiskConfig{}, nil, logger)
	r := newHandlerTestEngine(h, http.MethodPost, "/admin/global-mails", h.CreateGlobalMail)
	body := `{"title":"全服补偿","content":"c","reward_json":"{\"gold\":10}","start_at":100,"expire_at":200,"target_region":"local"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/global-mails", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", "super-secret-admin-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":1001`) {
		t.Fatalf("create global mail response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if mail.lastGlobal == nil || mail.lastGlobal.GetRewardJson() != `{"gold":10}` || mail.lastGlobal.GetTargetRegion() != "local" {
		t.Fatalf("create global mail request unexpected: %+v", mail.lastGlobal)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("audit log entries=%d want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if entries[0].Message != "admin audit" || fields["audit_action"] != "create_global_mail" ||
		fields["global_mail_id"] != int64(1001) || fields["request_id"] != "req-test-1" {
		t.Fatalf("audit log fields unexpected: entry=%+v fields=%+v", entries[0], fields)
	}
	for k, v := range fields {
		if strings.Contains(k, "token") || strings.Contains(strings.ToLower(fmt.Sprint(v)), "super-secret") {
			t.Fatalf("audit log leaked admin token field %s=%v", k, v)
		}
	}
}
