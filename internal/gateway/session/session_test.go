package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/pkg/auth"
	"ngame/pkg/config"
)

// fakeAccountClient 返回预设的会话信息并统计回源次数，用于验证本地缓存与失效行为。
type fakeAccountClient struct {
	accountv1.AccountClient
	calls   int
	info    *accountv1.SessionInfo
	err     error
	version int64
	status  int32
	exists  bool
}

func (f *fakeAccountClient) GetSession(_ context.Context, _ *accountv1.GetSessionRequest, _ ...grpc.CallOption) (*accountv1.SessionInfo, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.info != nil {
		return f.info, nil
	}
	return &accountv1.SessionInfo{SessionVersion: f.version, Status: f.status, Exists: f.exists}, nil
}

func newTestValidator(client accountv1.AccountClient) *Validator {
	return NewValidator(client, nil, config.JWTConfig{
		SessionLocalTTLSeconds: 5,
		SessionRedisTTLSeconds: 30,
	}, zap.NewNop())
}

// TestValidatorCacheMismatchBanAndFailOpen 覆盖会话版本校验的缓存、失效、版本不匹配、封禁与故障 fail-open。
func TestValidatorCacheMismatchBanAndFailOpen(t *testing.T) {
	ctx := context.Background()
	client := &fakeAccountClient{version: 1, exists: true}
	v := newTestValidator(client)
	claims := &auth.Claims{PlayerID: 7, SessionVersion: 1}

	if err := v.Validate(ctx, claims); err != nil {
		t.Fatalf("valid session rejected: %v", err)
	}
	if err := v.Validate(ctx, claims); err != nil {
		t.Fatalf("second valid session rejected: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("expected local cache reuse, GetSession calls=%d want 1", client.calls)
	}
	// 无 sv 的旧 token 视为版本 1，命中缓存也放行。
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7}); err != nil {
		t.Fatalf("legacy token without sv rejected: %v", err)
	}
	// 版本不匹配（登出后的旧 token）应拒绝。
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 2}); err == nil || !strings.Contains(err.Error(), "session") {
		t.Fatalf("version mismatch not rejected: err=%v", err)
	}
	if client.calls != 1 {
		t.Fatalf("mismatch should still hit local cache, calls=%d want 1", client.calls)
	}

	// Invalidate 后重新回源；账号升级到版本 2 并封禁。
	client.version = 2
	client.status = 1
	v.Invalidate(ctx, 7)
	err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 2})
	if err == nil || !strings.Contains(err.Error(), "banned") {
		t.Fatalf("banned account not rejected: err=%v", err)
	}
	if client.calls != 2 {
		t.Fatalf("invalidate should force reload, calls=%d want 2", client.calls)
	}

	// 解封后版本 2 生效，旧版本 1 立即失效。
	client.status = 0
	v.Invalidate(ctx, 7)
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 2}); err != nil {
		t.Fatalf("new version rejected: %v", err)
	}
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 1}); err == nil {
		t.Fatalf("old version still accepted after relogin")
	}

	// account 故障 fail-open 且不阻断请求。
	v.Invalidate(ctx, 7)
	client.err = errors.New("account unavailable")
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 2}); err != nil {
		t.Fatalf("fail-open should allow request on account failure: %v", err)
	}
	// 账号不存在按会话失效拒绝。
	v.Invalidate(ctx, 7)
	client.err = nil
	client.exists = false
	if err := v.Validate(ctx, &auth.Claims{PlayerID: 7, SessionVersion: 2}); err == nil {
		t.Fatalf("missing account should be rejected")
	}
}
