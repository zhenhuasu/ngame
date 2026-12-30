package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/handler"
	"ngame/pkg/auth"
	"ngame/pkg/config"
)

// socialRouterConfigClient 返回可控功能开关列表，并实现版本查询避免版本中间件回源空指针。
type socialRouterConfigClient struct {
	configv1.ConfigClient
	flags []*configv1.FeatureFlagInfo
}

func (s *socialRouterConfigClient) GetClientVersion(_ context.Context, req *configv1.GetClientVersionRequest, _ ...grpc.CallOption) (*configv1.ClientVersionInfo, error) {
	return &configv1.ClientVersionInfo{Platform: req.GetPlatform(), MinVersion: "1.0.0", LatestVersion: "1.0.0"}, nil
}

func (s *socialRouterConfigClient) ListFeatureFlags(_ context.Context, _ *configv1.ListFeatureFlagsRequest, _ ...grpc.CallOption) (*configv1.ListFeatureFlagsReply, error) {
	return &configv1.ListFeatureFlagsReply{Flags: s.flags}, nil
}

// socialRouterClient 捕获网关经过路由/开关/鉴权后转发到 social 的请求。
type socialRouterClient struct {
	socialv1.SocialClient
	friendReq   *socialv1.ListFriendsRequest
	bossReq     *socialv1.ListBossesRequest
	adminList   *socialv1.AdminListBossesRequest
	adminCreate *socialv1.AdminCreateBossRequest
	chatReq     *socialv1.ListChatMessagesRequest
}

func (s *socialRouterClient) ListFriends(_ context.Context, req *socialv1.ListFriendsRequest, _ ...grpc.CallOption) (*socialv1.ListFriendsReply, error) {
	s.friendReq = req
	return &socialv1.ListFriendsReply{}, nil
}

func (s *socialRouterClient) ListBosses(_ context.Context, req *socialv1.ListBossesRequest, _ ...grpc.CallOption) (*socialv1.ListBossesReply, error) {
	s.bossReq = req
	return &socialv1.ListBossesReply{}, nil
}

func (s *socialRouterClient) ListChatMessages(_ context.Context, req *socialv1.ListChatMessagesRequest, _ ...grpc.CallOption) (*socialv1.ListChatMessagesReply, error) {
	s.chatReq = req
	return &socialv1.ListChatMessagesReply{}, nil
}

func (s *socialRouterClient) AdminListBosses(_ context.Context, req *socialv1.AdminListBossesRequest, _ ...grpc.CallOption) (*socialv1.ListBossesReply, error) {
	s.adminList = req
	return &socialv1.ListBossesReply{}, nil
}

func (s *socialRouterClient) AdminCreateBoss(_ context.Context, req *socialv1.AdminCreateBossRequest, _ ...grpc.CallOption) (*socialv1.BossInfo, error) {
	s.adminCreate = req
	return &socialv1.BossInfo{BossId: "boss-1"}, nil
}

// socialRouterAdminClient 仅模拟会话管理员校验，返回预设权限集合。
type socialRouterAdminClient struct {
	adminv1.AdminClient
	profile *adminv1.AdminProfile
}

func (a *socialRouterAdminClient) VerifyAdminSession(_ context.Context, _ *adminv1.VerifyAdminSessionRequest, _ ...grpc.CallOption) (*adminv1.AdminProfile, error) {
	if a.profile == nil {
		return nil, status.Error(codes.Unauthenticated, "invalid session")
	}
	return a.profile, nil
}

// newSocialRouter 组装带社交下游与功能开关的最小网关引擎。
func newSocialRouter(flags []*configv1.FeatureFlagInfo, social socialv1.SocialClient, admin adminv1.AdminClient) http.Handler {
	cfg := &config.Config{
		JWT:  config.JWTConfig{Secret: "router-secret"},
		Risk: config.RiskConfig{AdminToken: "admin-secret"},
	}
	cli := &client.Clients{Config: &socialRouterConfigClient{flags: flags}, Social: social, Admin: admin}
	h := handler.New(cli, cfg.Risk, nil, zap.NewNop())
	return New(h, cfg, zap.NewNop(), nil, nil)
}

// doRouter 发起带可选 JWT 的请求并返回记录器。
func doRouter(t *testing.T, engine http.Handler, method, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	return w
}

// responseBody 解码统一响应；返回业务码与 data。
func responseBody(t *testing.T, w *httptest.ResponseRecorder) (int, map[string]any) {
	t.Helper()
	var resp struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v body=%s", err, w.Body.String())
	}
	return resp.Code, resp.Data
}

// TestSocialFeatureFlagRouting 验证社交路由受功能开关控制（默认关闭、Region/百分比灰度）并正确转发生效玩家。
func TestSocialFeatureFlagRouting(t *testing.T) {
	flags := []*configv1.FeatureFlagInfo{
		{Name: "social.friend", Enabled: true, Percentage: 100},
		{Name: "social.chat", Enabled: true, Regions: []string{"cn"}, Percentage: 100},
		{Name: "social.boss", Enabled: false, Percentage: 100},
	}
	social := &socialRouterClient{}
	engine := newSocialRouter(flags, social, nil)
	tokenCn, _ := auth.SignWithRegion("router-secret", 1001, "cn", time.Hour)
	tokenUs, _ := auth.SignWithRegion("router-secret", 1001, "us", time.Hour)

	// 未登录先被 JWT 鉴权拦截（证明路由已注册）
	w := doRouter(t, engine, http.MethodGet, "/api/v1/friends", "", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no token friends status=%d body=%s", w.Code, w.Body.String())
	}
	// social.friend 全局开启：请求放行并转发登录玩家 ID
	w = doRouter(t, engine, http.MethodGet, "/api/v1/friends?limit=10", tokenCn, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("friends enabled status=%d body=%s", w.Code, w.Body.String())
	}
	if code, _ := responseBody(t, w); code != 0 {
		t.Fatalf("friends enabled code=%d", code)
	}
	if social.friendReq == nil || social.friendReq.GetPlayerId() != 1001 || social.friendReq.GetLimit() != 10 {
		t.Fatalf("friends request not forwarded: %+v", social.friendReq)
	}
	// social.chat 仅 cn Region：cn 放行，us 返回 403 + 功能禁用文案
	w = doRouter(t, engine, http.MethodGet, "/api/v1/chat/messages?channel=world", tokenCn, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cn chat status=%d body=%s", w.Code, w.Body.String())
	}
	if social.chatReq == nil || social.chatReq.GetPlayerId() != 1001 || social.chatReq.GetChannel() != "world" {
		t.Fatalf("chat request not forwarded: %+v", social.chatReq)
	}
	w = doRouter(t, engine, http.MethodGet, "/api/v1/chat/messages", tokenUs, "", nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "feature disabled: social.chat") {
		t.Fatalf("us chat want 403 disabled, got status=%d body=%s", w.Code, w.Body.String())
	}
	// social.boss 默认关闭
	w = doRouter(t, engine, http.MethodGet, "/api/v1/bosses", tokenCn, "", nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "feature disabled: social.boss") {
		t.Fatalf("boss disabled want 403, got status=%d body=%s", w.Code, w.Body.String())
	}
	// 未配置的开关名一律默认关闭
	emptyFlagsEngine := newSocialRouter(nil, social, nil)
	w = doRouter(t, emptyFlagsEngine, http.MethodGet, "/api/v1/friends", tokenCn, "", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing flag should default closed: status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestSocialAdminRoutesPermissions 验证管理端社交路由注册、会话管理员权限校验与操作人身份透传。
func TestSocialAdminRoutesPermissions(t *testing.T) {
	reader := &socialRouterAdminClient{profile: &adminv1.AdminProfile{
		Id: 7001, Username: "reader", Status: "active", Permissions: []string{"social:read"},
	}}
	writer := &socialRouterAdminClient{profile: &adminv1.AdminProfile{
		Id: 7002, Username: "writer", Status: "active", Permissions: []string{"social:read", "social:write"},
	}}
	social := &socialRouterClient{}
	engine := newSocialRouter(nil, social, reader)

	// 无认证 401（证明管理端社交路由已注册）
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/admin/social/bosses"},
		{http.MethodPost, "/api/v1/admin/social/bosses"},
		{http.MethodPost, "/api/v1/admin/social/bosses/boss-1/settle"},
		{http.MethodPost, "/api/v1/admin/social/system-messages"},
		{http.MethodDelete, "/api/v1/admin/social/chat/messages/1"},
		{http.MethodGet, "/api/v1/admin/social/chat/reports"},
		{http.MethodPost, "/api/v1/admin/social/chat/reports/1/resolve"},
	} {
		w := doRouter(t, engine, tc.method, tc.path, "", "", nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status=%d want 401 body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 仅 read 权限：GET 列表放行，POST 写操作被 requirePerm 拒绝
	w := doRouter(t, engine, http.MethodGet, "/api/v1/admin/social/bosses?status=active", "reader-token", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("reader list status=%d body=%s", w.Code, w.Body.String())
	}
	if social.adminList == nil || social.adminList.GetOperatorId() != 7001 || social.adminList.GetOperator() != "reader" {
		t.Fatalf("admin list operator not propagated: %+v", social.adminList)
	}
	w = doRouter(t, engine, http.MethodPost, "/api/v1/admin/social/bosses", "reader-token",
		`{"scope":"world","name":"boss","level":1,"max_hp":100,"stage_id":1,"damage_base":1}`, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("reader create boss status=%d want 403 body=%s", w.Code, w.Body.String())
	}
	if social.adminCreate != nil {
		t.Fatalf("reader should not reach social service: %+v", social.adminCreate)
	}

	// 具备 social:write 的管理员：写操作放行并透传真实 operator_id/operator/request_id
	engine = newSocialRouter(nil, social, writer)
	w = doRouter(t, engine, http.MethodPost, "/api/v1/admin/social/bosses", "writer-token",
		`{"scope":"world","name":"boss","level":1,"max_hp":100,"stage_id":1,"damage_base":1}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("writer create boss status=%d body=%s", w.Code, w.Body.String())
	}
	if social.adminCreate == nil || social.adminCreate.GetOperatorId() != 7002 || social.adminCreate.GetOperator() != "writer" {
		t.Fatalf("admin create operator not propagated: %+v", social.adminCreate)
	}

	// 静态 X-Admin-Token break-glass：权限通配放行，操作人为 admin_token
	engine = newSocialRouter(nil, social, nil)
	social.adminCreate = nil
	w = doRouter(t, engine, http.MethodPost, "/api/v1/admin/social/bosses", "",
		`{"scope":"world","name":"boss","level":1,"max_hp":100,"stage_id":1,"damage_base":1}`,
		map[string]string{"X-Admin-Token": "admin-secret"})
	if w.Code != http.StatusOK {
		t.Fatalf("static token create boss status=%d body=%s", w.Code, w.Body.String())
	}
	if social.adminCreate == nil || social.adminCreate.GetOperatorId() != 0 || social.adminCreate.GetOperator() != "admin_token" {
		t.Fatalf("static token operator unexpected: %+v", social.adminCreate)
	}
}
