package auth

import (
	"testing"
	"time"
)

// TestSignAndParse 验证正常签发/解析、错误密钥拒绝与过期拒绝。
func TestSignAndParse(t *testing.T) {
	token, err := Sign("secret", 42, time.Hour)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	claims, err := Parse("secret", token)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if claims.PlayerID != 42 {
		t.Fatalf("got player %d want 42", claims.PlayerID)
	}
	if _, err := Parse("wrong-secret", token); err == nil {
		t.Fatal("token should be rejected with wrong secret")
	}
	if _, err := Parse("secret", token+"x"); err == nil {
		t.Fatal("tampered token should be rejected")
	}

	expired, err := Sign("secret", 1, -time.Minute)
	if err != nil {
		t.Fatalf("sign expired: %v", err)
	}
	if _, err := Parse("secret", expired); err == nil {
		t.Fatal("expired token should be rejected")
	}
}
