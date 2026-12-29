package governance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
)

// fakeConfigClient 模拟 config 服务版本与开关查询，并记录调用次数用于验证缓存。
type fakeConfigClient struct {
	configv1.ConfigClient
	versionResp map[string]*configv1.ClientVersionInfo
	flagsResp   []*configv1.FeatureFlagInfo
	versionErr  error
	flagErr     error
	versionCall int
	flagCall    int
}

func (f *fakeConfigClient) GetClientVersion(_ context.Context, req *configv1.GetClientVersionRequest, _ ...grpc.CallOption) (*configv1.ClientVersionInfo, error) {
	f.versionCall++
	if f.versionErr != nil {
		return nil, f.versionErr
	}
	if info := f.versionResp[req.GetPlatform()]; info != nil {
		return info, nil
	}
	if info := f.versionResp["all"]; info != nil {
		return info, nil
	}
	return &configv1.ClientVersionInfo{Platform: req.GetPlatform(), MinVersion: "1.0.0", LatestVersion: "1.0.0"}, nil
}

func (f *fakeConfigClient) ListFeatureFlags(_ context.Context, _ *configv1.ListFeatureFlagsRequest, _ ...grpc.CallOption) (*configv1.ListFeatureFlagsReply, error) {
	f.flagCall++
	if f.flagErr != nil {
		return nil, f.flagErr
	}
	return &configv1.ListFeatureFlagsReply{Flags: f.flagsResp}, nil
}

// newVersionTestEngine 构造挂载版本中间件的最小 gin 引擎，并注册常见路由便于断言状态码。
func newVersionTestEngine(gov *Governor) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gov.Middleware())
	ok := func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) }
	paths := []string{
		"/healthz", "/api/v1/ping", "/api/v1/auth/login", "/api/v1/config/client-version",
		"/api/v1/payment/notify", "/api/v1/admin/players/1/ban",
	}
	for _, p := range paths {
		r.GET(p, ok)
		r.POST(p, ok)
	}
	return r
}

// TestVersionMiddlewareRejectsAndAllows 验证低版本/强更拦截返回 426 + 42600，正常版本与强制最新版本放行。
func TestVersionMiddlewareRejectsAndAllows(t *testing.T) {
	fake := &fakeConfigClient{versionResp: map[string]*configv1.ClientVersionInfo{
		"android": {
			Platform: "android", MinVersion: "1.2.0", LatestVersion: "1.5.0", ForceUpdate: true,
			DownloadUrl: "https://example.com/app.apk", Announcement: "请升级",
		},
	}}
	gov := New(fake, nil, config.VersionGovernanceConfig{Enabled: true, ClientVersionCacheSeconds: 60}, zap.NewNop())
	r := newVersionTestEngine(gov)

	do := func(method, path, ver, platform string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if ver != "" {
			req.Header.Set("X-Client-Version", ver)
		}
		if platform != "" {
			req.Header.Set("X-Platform", platform)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 低于 min_version：拒绝并返回升级信息。
	w := do(http.MethodGet, "/api/v1/ping", "1.1.9", "android")
	if w.Code != http.StatusUpgradeRequired {
		t.Fatalf("low version status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Platform      string `json:"platform"`
			MinVersion    string `json:"min_version"`
			LatestVersion string `json:"latest_version"`
			ForceUpdate   bool   `json:"force_update"`
			DownloadURL   string `json:"download_url"`
			Announcement  string `json:"announcement"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Code != errcode.UpgradeRequired || resp.Data.Platform != "android" ||
		resp.Data.MinVersion != "1.2.0" || resp.Data.LatestVersion != "1.5.0" ||
		!resp.Data.ForceUpdate || resp.Data.DownloadURL == "" || resp.Data.Announcement != "请升级" {
		t.Fatalf("upgrade response unexpected: %+v body=%s", resp, w.Body.String())
	}

	// force_update=true：达到 min 但低于 latest 仍拒绝。
	if w := do(http.MethodGet, "/api/v1/ping", "1.2.0", "android"); w.Code != http.StatusUpgradeRequired {
		t.Fatalf("force update status=%d body=%s", w.Code, w.Body.String())
	}
	// 达到 latest 放行。
	if w := do(http.MethodGet, "/api/v1/ping", "1.5.0", "android"); w.Code != http.StatusOK {
		t.Fatalf("latest version status=%d body=%s", w.Code, w.Body.String())
	}
	// 缺失版本头默认放行且不触发 config RPC。
	before := fake.versionCall
	if w := do(http.MethodGet, "/api/v1/ping", "", "android"); w.Code != http.StatusOK {
		t.Fatalf("missing header status=%d body=%s", w.Code, w.Body.String())
	}
	if fake.versionCall != before {
		t.Fatalf("missing header should skip config call: before=%d after=%d", before, fake.versionCall)
	}
}

// TestVersionMiddlewareStrictHeaderAndExemptions 验证 strict_header 拦截缺失版本头与豁免路径放行。
func TestVersionMiddlewareStrictHeaderAndExemptions(t *testing.T) {
	fake := &fakeConfigClient{versionResp: map[string]*configv1.ClientVersionInfo{
		"all": {Platform: "all", MinVersion: "1.0.0", LatestVersion: "1.0.0"},
	}}
	gov := New(fake, nil, config.VersionGovernanceConfig{Enabled: true, StrictHeader: true}, zap.NewNop())
	r := newVersionTestEngine(gov)
	call := func(method, path, ver string) int {
		req := httptest.NewRequest(method, path, nil)
		if ver != "" {
			req.Header.Set("X-Client-Version", ver)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := call(http.MethodGet, "/api/v1/ping", ""); code != http.StatusUpgradeRequired {
		t.Fatalf("strict missing header code=%d want 426", code)
	}
	if code := call(http.MethodGet, "/api/v1/ping", "1.0.0"); code != http.StatusOK {
		t.Fatalf("strict valid header code=%d want 200", code)
	}
	// 豁免路径即使严格模式且缺头/低版本也放行。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodPost, "/api/v1/auth/login"},
		{http.MethodGet, "/api/v1/config/client-version"},
		{http.MethodPost, "/api/v1/payment/notify"},
		{http.MethodPost, "/api/v1/admin/players/1/ban"},
	} {
		if code := call(tc.method, tc.path, ""); code != http.StatusOK {
			t.Fatalf("exempt %s %s code=%d want 200", tc.method, tc.path, code)
		}
	}
}

// TestVersionMiddlewareDegradeAndStaleCache 验证配置不可用时无缓存 fail-open、有旧缓存按旧缓存判定。
func TestVersionMiddlewareDegradeAndStaleCache(t *testing.T) {
	fake := &fakeConfigClient{
		versionResp: map[string]*configv1.ClientVersionInfo{
			"all": {Platform: "all", MinVersion: "1.2.0", LatestVersion: "1.5.0"},
		},
		versionErr: errors.New("config down"),
	}
	gov := New(fake, nil, config.VersionGovernanceConfig{Enabled: true, ClientVersionCacheSeconds: 60}, zap.NewNop())
	r := newVersionTestEngine(gov)
	call := func(ver string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/ping", nil)
		req.Header.Set("X-Client-Version", ver)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("1.0.0"); code != http.StatusOK {
		t.Fatalf("degraded without cache should fail-open: code=%d", code)
	}

	// 恢复正常拉取一次写入旧缓存，随后过期并再次故障。
	fake.versionErr = nil
	if code := call("1.3.0"); code != http.StatusOK {
		t.Fatalf("warm cache code=%d", code)
	}
	gov.verMu.Lock()
	entry := gov.versionCache["all"]
	entry.expires = time.Now().Add(-time.Second)
	gov.versionCache["all"] = entry
	gov.verMu.Unlock()
	fake.versionErr = errors.New("config down again")
	if code := call("1.0.0"); code != http.StatusUpgradeRequired {
		t.Fatalf("degraded with stale cache should still reject low version: code=%d", code)
	}
	if code := call("1.3.0"); code != http.StatusOK {
		t.Fatalf("degraded with stale cache should allow valid version: code=%d", code)
	}
}

// TestFeatureFlagVisibilityRules 验证功能开关的启用、Region、白名单与确定性百分比判定顺序。
func TestFeatureFlagVisibilityRules(t *testing.T) {
	fake := &fakeConfigClient{flagsResp: []*configv1.FeatureFlagInfo{
		{Name: "off", Enabled: false, Percentage: 100},
		{Name: "global", Enabled: true, Percentage: 100, Description: "all"},
		{Name: "cn_only", Enabled: true, Regions: []string{"cn"}, Percentage: 100},
		{Name: "white_cn", Enabled: true, Regions: []string{"cn"}, WhitelistPlayerIds: []int64{1001}, Percentage: 0},
		{Name: "half", Enabled: true, Percentage: 50},
	}}
	gov := New(fake, nil, config.VersionGovernanceConfig{Enabled: true, FeatureFlagCacheSeconds: 60}, zap.NewNop())

	names := func(list []VisibleFlag) map[string]bool {
		out := map[string]bool{}
		for _, f := range list {
			out[f.Name] = true
		}
		return out
	}

	cn := names(gov.VisibleFeatureFlags(context.Background(), "cn", 1001))
	if cn["off"] || !cn["global"] || !cn["cn_only"] || !cn["white_cn"] {
		t.Fatalf("cn visibility unexpected: %+v", cn)
	}
	// 非白名单玩家在 cn 区域且百分比 0 时不可见。
	other := names(gov.VisibleFeatureFlags(context.Background(), "CN", 1002))
	if other["white_cn"] || !other["cn_only"] {
		t.Fatalf("non-whitelist visibility unexpected: %+v", other)
	}
	// 空 region 不匹配带区域限制的开关。
	empty := names(gov.VisibleFeatureFlags(context.Background(), "", 1001))
	if empty["cn_only"] || empty["white_cn"] || !empty["global"] {
		t.Fatalf("empty region visibility unexpected: %+v", empty)
	}
	// 百分比判定使用确定性哈希：同一 name/player 多次结果一致。
	bucket := flagBucket("half", 1001)
	if bucket < 0 || bucket >= 100 {
		t.Fatalf("bucket out of range: %d", bucket)
	}
	for i := 0; i < 5; i++ {
		if got := flagBucket("half", 1001); got != bucket {
			t.Fatalf("bucket not deterministic: %d vs %d", got, bucket)
		}
	}
	if got := flagVisible(flagData{Name: "half", Enabled: true, Percentage: int32(bucket + 1)}, "cn", 1001); !got {
		t.Fatal("bucket+1 percentage should include player")
	}
	if got := flagVisible(flagData{Name: "half", Enabled: true, Percentage: int32(bucket)}, "cn", 1001); got {
		t.Fatal("bucket percentage should exclude player")
	}
	// 本地缓存 TTL 内只回源一次。
	if fake.flagCall != 1 {
		t.Fatalf("flag RPC calls=%d want 1 within cache TTL", fake.flagCall)
	}
}

// TestFeatureFlagDegradesClosed 验证 config 不可用时默认关闭并返回空列表。
func TestFeatureFlagDegradesClosed(t *testing.T) {
	fake := &fakeConfigClient{flagErr: errors.New("config down")}
	gov := New(fake, nil, config.VersionGovernanceConfig{Enabled: true}, zap.NewNop())
	if got := gov.VisibleFeatureFlags(context.Background(), "cn", 1001); len(got) != 0 {
		t.Fatalf("degraded should return empty flags, got %+v", got)
	}
}
