package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"ngame/internal/gateway/client"
	"ngame/internal/gateway/handler"
	"ngame/pkg/config"
)

// TestRankSeasonRoutesRegistered 验证批次 4 新增的赛季榜/快照/管理端路由与旧 rank/:stage_id
// 静态通配共存不触发 gin 路由冲突 panic；未带 JWT 或 X-Admin-Token 时由对应中间件拦截。
func TestRankSeasonRoutesRegistered(t *testing.T) {
	cfg := &config.Config{Risk: config.RiskConfig{AdminToken: "admin-secret"}}
	h := handler.New(&client.Clients{}, cfg.Risk, nil, zap.NewNop())
	engine := New(h, cfg, zap.NewNop(), nil, nil)
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/rank/1"},
		{http.MethodGet, "/api/v1/rank/1?season=123"},
		{http.MethodGet, "/api/v1/rank/seasons"},
		{http.MethodGet, "/api/v1/rank/seasons/123"},
		{http.MethodGet, "/api/v1/rank/seasons/123/snapshots"},
		{http.MethodPost, "/api/v1/admin/rank/seasons"},
		{http.MethodPost, "/api/v1/admin/rank/seasons/123/status"},
		{http.MethodPost, "/api/v1/admin/rank/seasons/123/settle"},
		{http.MethodGet, "/api/v1/admin/players/1001"},
		{http.MethodPost, "/api/v1/admin/players/1001/rewards"},
		{http.MethodPost, "/api/v1/admin/players/1001/mails"},
		{http.MethodPost, "/api/v1/admin/players/1001/ban"},
		{http.MethodPost, "/api/v1/admin/players/1001/unban"},
		{http.MethodPost, "/api/v1/admin/players/1001/kick"},
		{http.MethodPost, "/api/v1/admin/players/1001/mute"},
		{http.MethodGet, "/api/v1/admin/audit-logs"},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		engine.ServeHTTP(w, req)
		if w.Code == http.StatusNotFound {
			t.Fatalf("%s %s not registered: status=404 body=%s", tc.method, tc.path, w.Body.String())
		}
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s expected 401 without auth, got %d body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}
