package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"ngame/pkg/auth"
)

// TestJWTAuth 验证 JWT 中间件：合法令牌放行并注入 player_id，缺失/非法令牌返回 401。
func TestJWTAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(JWTAuth("secret"))
	r.GET("/me", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"player_id": PlayerID(c)})
	})

	token, err := auth.Sign("secret", 42, time.Hour)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		PlayerID int64 `json:"player_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.PlayerID != 42 {
		t.Fatalf("got player %d want 42", body.PlayerID)
	}

	for _, header := range []string{"", "Bearer bad-token", token} {
		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("header %q: status=%d want 401", header, w.Code)
		}
	}
}

// TestJWTAuthWithValidator 验证附加校验器拒绝时返回 401，通过时正常放行。
func TestJWTAuthWithValidator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(JWTAuthWithValidator("secret", func(_ context.Context, claims *auth.Claims) error {
		if claims.SessionVersion != 2 {
			return context.Canceled
		}
		return nil
	}))
	r.GET("/me", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"player_id": PlayerID(c)}) })

	oldToken, err := auth.Sign("secret", 42, time.Hour) // 默认 sv=1，被校验器拒绝
	if err != nil {
		t.Fatalf("sign old token: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("Authorization", "Bearer "+oldToken)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("rejected token status=%d want 401", w.Code)
	}

	newToken, err := auth.SignWithSession("secret", 42, "", 2, time.Hour)
	if err != nil {
		t.Fatalf("sign new token: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("Authorization", "Bearer "+newToken)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid token status=%d body=%s", w.Code, w.Body.String())
	}
}
