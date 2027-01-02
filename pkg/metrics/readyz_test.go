package metrics

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestReadinessHandler 验证 /readyz 在未注册检查、检查通过/失败时的状态码与响应体。
func TestReadinessHandler(t *testing.T) {
	// 测试结束后清除全局注册，避免污染同包其他测试。
	defer SetReadiness(nil)

	cases := []struct {
		name       string
		check      func() error
		wantCode   int
		wantStatus string
	}{
		{name: "default ready", check: nil, wantCode: http.StatusOK, wantStatus: "ready"},
		{name: "check pass", check: func() error { return nil }, wantCode: http.StatusOK, wantStatus: "ready"},
		{name: "check fail", check: func() error { return errors.New("background workers not running: tick") }, wantCode: http.StatusServiceUnavailable, wantStatus: "not_ready"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			SetReadiness(tc.check)
			rec := httptest.NewRecorder()
			readinessHandler(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("status code = %d, want %d", rec.Code, tc.wantCode)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("content-type = %q, want application/json", got)
			}
			var body struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", body.Status, tc.wantStatus)
			}
			if tc.wantCode == http.StatusServiceUnavailable && body.Reason == "" {
				t.Fatal("not_ready response should include reason")
			}
		})
	}
}
