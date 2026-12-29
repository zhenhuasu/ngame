package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/gateway/client"
	"ngame/internal/gateway/governance"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// fakeConfigClient 返回预设客户端版本与功能开关，便于断言处理器参数透传。
type fakeConfigClient struct {
	configv1.ConfigClient
	versionReq  *configv1.GetClientVersionRequest
	versionResp *configv1.ClientVersionInfo
	flagsResp   *configv1.ListFeatureFlagsReply
	err         error
}

func (f *fakeConfigClient) GetClientVersion(_ context.Context, req *configv1.GetClientVersionRequest, _ ...grpc.CallOption) (*configv1.ClientVersionInfo, error) {
	f.versionReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.versionResp != nil {
		return f.versionResp, nil
	}
	return &configv1.ClientVersionInfo{
		Platform: req.GetPlatform(), MinVersion: "1.2.0", LatestVersion: "1.5.0",
		ForceUpdate: true, DownloadUrl: "https://example.com/android.apk", Announcement: "请升级",
	}, nil
}

func (f *fakeConfigClient) ListFeatureFlags(_ context.Context, _ *configv1.ListFeatureFlagsRequest, _ ...grpc.CallOption) (*configv1.ListFeatureFlagsReply, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.flagsResp != nil {
		return f.flagsResp, nil
	}
	return &configv1.ListFeatureFlagsReply{Flags: []*configv1.FeatureFlagInfo{
		{Name: "global", Enabled: true, Percentage: 100, Description: "all"},
		{Name: "cn_only", Enabled: true, Regions: []string{"cn"}, Percentage: 100},
	}}, nil
}

// TestGetClientVersionHandler 验证版本查询处理器按 query/header 选择平台并组装响应字段。
func TestGetClientVersionHandler(t *testing.T) {
	fake := &fakeConfigClient{}
	h := New(&client.Clients{Config: fake}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/config/client-version", h.GetClientVersion)

	req := httptest.NewRequest(http.MethodGet, "/config/client-version?platform=android", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || fake.versionReq.GetPlatform() != "android" {
		t.Fatalf("client-version unexpected: status=%d req=%+v body=%s", w.Code, fake.versionReq, w.Body.String())
	}
	data := decodeData(t, w.Body.Bytes())
	if data["platform"] != "android" || data["min_version"] != "1.2.0" ||
		data["latest_version"] != "1.5.0" || data["force_update"] != true ||
		data["download_url"] != "https://example.com/android.apk" || data["announcement"] != "请升级" {
		t.Fatalf("client-version data unexpected: %+v", data)
	}

	// 未带 query 时回退 X-Platform 头。
	req = httptest.NewRequest(http.MethodGet, "/config/client-version", nil)
	req.Header.Set("X-Platform", "ios")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || fake.versionReq.GetPlatform() != "ios" {
		t.Fatalf("client-version header platform unexpected: req=%+v", fake.versionReq)
	}

	fake.err = status.Error(codes.Unavailable, "down")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/config/client-version", nil))
	// Unavailable 映射为 50000 业务码，仍为 HTTP 200 统一响应。
	var resp struct {
		Code int `json:"code"`
	}
	if err := jsonUnmarshal(w.Body.Bytes(), &resp); err != nil || resp.Code != errcode.Internal {
		t.Fatalf("downstream error code unexpected: body=%s err=%v", w.Body.String(), err)
	}
}

// TestListFeatureFlagsHandler 验证功能开关接口按 JWT 上下文 Region/PlayerID 过滤并返回可见开关。
func TestListFeatureFlagsHandler(t *testing.T) {
	fake := &fakeConfigClient{}
	gov := governance.New(fake, nil, config.VersionGovernanceConfig{Enabled: true}, zap.NewNop())
	h := New(&client.Clients{Config: fake}, config.RiskConfig{}, nil, zap.NewNop())
	h.Governance = gov

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpx.ContextPlayerID, int64(1001))
		c.Set(httpx.ContextRegion, "cn")
		c.Next()
	})
	r.GET("/feature-flags", h.ListFeatureFlags)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/feature-flags", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("feature-flags status=%d body=%s", w.Code, w.Body.String())
	}
	data := decodeData(t, w.Body.Bytes())
	flags, _ := data["flags"].([]any)
	if len(flags) != 2 {
		t.Fatalf("feature flags unexpected: %+v", data)
	}

	// 无治理组件时安全返回空列表。
	h.Governance = nil
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/feature-flags", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("nil governance status=%d", w.Code)
	}
	flags, _ = decodeData(t, w.Body.Bytes())["flags"].([]any)
	if len(flags) != 0 {
		t.Fatalf("nil governance should return empty flags: %+v", flags)
	}
}

// jsonUnmarshal 是测试内简短 JSON 解析封装，避免与既有 helper 命名冲突。
func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
