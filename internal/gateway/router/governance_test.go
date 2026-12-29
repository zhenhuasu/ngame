package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/handler"
	"ngame/pkg/config"
)

// stubConfigClient 仅实现版本查询，供路由与版本中间件联调测试使用。
type stubConfigClient struct {
	configv1.ConfigClient
}

func (s *stubConfigClient) GetClientVersion(_ context.Context, req *configv1.GetClientVersionRequest, _ ...grpc.CallOption) (*configv1.ClientVersionInfo, error) {
	return &configv1.ClientVersionInfo{
		Platform: req.GetPlatform(), MinVersion: "1.2.0", LatestVersion: "1.5.0",
		ForceUpdate: false, DownloadUrl: "https://example.com/a.apk", Announcement: "请升级",
	}, nil
}

// TestBatchCRoutesAndVersionMiddleware 验证批次 C 新路由注册、版本强更拦截/豁免与旧客户端缺头默认放行。
func TestBatchCRoutesAndVersionMiddleware(t *testing.T) {
	cfg := &config.Config{
		Risk:              config.RiskConfig{AdminToken: "admin-secret"},
		VersionGovernance: config.VersionGovernanceConfig{Enabled: true, StrictHeader: false, ClientVersionCacheSeconds: 60},
	}
	h := handler.New(&client.Clients{Config: &stubConfigClient{}}, cfg.Risk, nil, zap.NewNop())
	engine := New(h, cfg, zap.NewNop(), nil, nil)

	do := func(method, path, version, platform, adminToken string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if version != "" {
			req.Header.Set("X-Client-Version", version)
		}
		if platform != "" {
			req.Header.Set("X-Platform", platform)
		}
		if adminToken != "" {
			req.Header.Set("X-Admin-Token", adminToken)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}

	// 新增受保护路由：未带认证应为 401 而非 404，证明路由已注册。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/feature-flags"},
		{http.MethodPost, "/api/v1/admin/players/1001/unlock-login"},
	} {
		w := do(tc.method, tc.path, "1.5.0", "android", "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status=%d want 401 body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 公开版本查询接口始终豁免强更拦截，且返回 fake 配置。
	w := do(http.MethodGet, "/api/v1/config/client-version", "1.0.0", "android", "")
	if w.Code != http.StatusOK {
		t.Fatalf("client-version status=%d body=%s", w.Code, w.Body.String())
	}
	var versionResp struct {
		Code int `json:"code"`
		Data struct {
			Platform      string `json:"platform"`
			LatestVersion string `json:"latest_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &versionResp); err != nil || versionResp.Code != 0 ||
		versionResp.Data.Platform != "android" || versionResp.Data.LatestVersion != "1.5.0" {
		t.Fatalf("client-version response unexpected: body=%s err=%v", w.Body.String(), err)
	}

	// 低版本访问普通业务路由：被版本中间件以 HTTP 426 + 业务码 42600 拦截。
	w = do(http.MethodGet, "/api/v1/rank/1", "1.0.0", "android", "")
	if w.Code != http.StatusUpgradeRequired || !strings.Contains(w.Body.String(), `"code":42600`) {
		t.Fatalf("low version status=%d want 426 body=%s", w.Code, w.Body.String())
	}
	// 满足最低版本后放行到后续 JWT 鉴权（无 token 返回 401）。
	w = do(http.MethodGet, "/api/v1/rank/1", "1.2.0", "android", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("valid version status=%d want 401 body=%s", w.Code, w.Body.String())
	}
	// 缺失版本头默认放行到 JWT 鉴权，兼容旧客户端。
	w = do(http.MethodGet, "/api/v1/rank/1", "", "android", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing version header status=%d want 401 body=%s", w.Code, w.Body.String())
	}
	// /healthz 与管理端接口豁免版本拦截；管理端即使下游未注入也返回业务错误而非 426。
	if w := do(http.MethodGet, "/healthz", "1.0.0", "android", ""); w.Code != http.StatusOK {
		t.Fatalf("healthz status=%d want 200", w.Code)
	}
	w = do(http.MethodPost, "/api/v1/admin/players/1001/unlock-login", "1.0.0", "android", "admin-secret")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"code":42600`) {
		t.Fatalf("admin exempt unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
}
