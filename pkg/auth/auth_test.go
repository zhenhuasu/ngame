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

// TestSignWithSession 验证 JWT sv 字段签发、默认版本 1 与 Region 透传。
func TestSignWithSession(t *testing.T) {
	token, err := SignWithSession("secret", 7, "region1", 3, time.Hour)
	if err != nil {
		t.Fatalf("sign with session: %v", err)
	}
	claims, err := Parse("secret", token)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if claims.PlayerID != 7 || claims.Region != "region1" || claims.SessionVersion != 3 {
		t.Fatalf("claims unexpected: %+v", claims)
	}
	legacy, err := SignWithRegion("secret", 8, "", time.Hour)
	if err != nil {
		t.Fatalf("sign with region: %v", err)
	}
	legacyClaims, err := Parse("secret", legacy)
	if err != nil || legacyClaims.SessionVersion != 1 {
		t.Fatalf("default session version should be 1: claims=%+v err=%v", legacyClaims, err)
	}
}
