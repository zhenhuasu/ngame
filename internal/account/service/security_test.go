package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/pkg/config"
	redisx "ngame/pkg/redis"
)

// fakeLoginGuard 是内存版登录失败守卫，便于模拟阈值、解锁与 Redis 故障。
type fakeLoginGuard struct {
	maxFailures int
	failures    map[string]int
	locked      map[string]bool
	err         error
}

func newFakeLoginGuard(maxFailures int) *fakeLoginGuard {
	return &fakeLoginGuard{
		maxFailures: maxFailures,
		failures:    map[string]int{},
		locked:      map[string]bool{},
	}
}

func (f *fakeLoginGuard) Locked(_ context.Context, username string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.locked[username], nil
}

func (f *fakeLoginGuard) RecordFailure(_ context.Context, username string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	f.failures[username]++
	if f.failures[username] >= f.maxFailures {
		f.failures[username] = 0
		f.locked[username] = true
		return true, nil
	}
	return false, nil
}

func (f *fakeLoginGuard) Clear(_ context.Context, username string) error {
	if f.err != nil {
		return f.err
	}
	delete(f.failures, username)
	return nil
}

func (f *fakeLoginGuard) Unlock(_ context.Context, username string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	was := f.locked[username]
	delete(f.failures, username)
	delete(f.locked, username)
	return was, nil
}

// withGuard 为测试服务注入自定义阈值与守卫。
func withGuard(t *testing.T, svc *Service, maxFailures int, failClosed bool) *fakeLoginGuard {
	t.Helper()
	guard := newFakeLoginGuard(maxFailures)
	svc.security = normalizeAccountSecurity(config.AccountSecurityConfig{
		MaxFailures: maxFailures, FailWindowSeconds: 60, LockSeconds: 60, RedisFailClosed: failClosed,
	})
	svc.guard = guard
	return guard
}

// TestLoginLockoutAndAdminUnlock 验证连续失败触发锁定、锁定期正确密码仍被拒、管理员解锁恢复登录。
func TestLoginLockoutAndAdminUnlock(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	withGuard(t, svc, 3, false)

	reg, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "lock_user", Password: "secret1"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	playerID := reg.GetPlayerId()

	// 前两次失败返回统一凭证错误。
	for i := 0; i < 2; i++ {
		_, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "lock_user", Password: "wrong"})
		if status.Code(err) != codes.Unauthenticated {
			t.Fatalf("failure %d code=%v want Unauthenticated", i+1, status.Code(err))
		}
	}
	// 第 3 次失败触发锁定，本次仍返回统一凭证错误避免枚举。
	_, err = svc.Login(ctx, &accountv1.LoginRequest{Username: "lock_user", Password: "wrong"})
	if status.Code(err) != codes.Unauthenticated || status.Convert(err).Message() != "invalid username or password" {
		t.Fatalf("third failure err=%v", err)
	}
	// 锁定期间即使密码正确也拒绝。
	_, err = svc.Login(ctx, &accountv1.LoginRequest{Username: "lock_user", Password: "secret1"})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("locked correct password code=%v want ResourceExhausted", status.Code(err))
	}

	unlock, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: playerID})
	if err != nil || !unlock.GetOk() || unlock.GetUsername() != "lock_user" || !unlock.GetWasLocked() {
		t.Fatalf("admin unlock unexpected: reply=%+v err=%v", unlock, err)
	}
	// 重复解锁幂等且 was_locked=false。
	again, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: playerID})
	if err != nil || !again.GetOk() || again.GetWasLocked() {
		t.Fatalf("second unlock unexpected: reply=%+v err=%v", again, err)
	}
	login, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "lock_user", Password: "secret1"})
	if err != nil || login.GetPlayerId() != playerID {
		t.Fatalf("login after unlock: reply=%+v err=%v", login, err)
	}
}

// TestLoginSuccessClearsFailures 验证成功登录清零失败计数，后续单次失败不会误触发锁定。
func TestLoginSuccessClearsFailures(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	guard := withGuard(t, svc, 2, false)
	if _, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "clear_user", Password: "secret1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "clear_user", Password: "wrong"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("first failure code=%v", status.Code(err))
	}
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "clear_user", Password: "secret1"}); err != nil {
		t.Fatalf("login after one failure: %v", err)
	}
	if guard.failures["clear_user"] != 0 {
		t.Fatalf("failures not cleared: %d", guard.failures["clear_user"])
	}
	// 清零后再次失败一次不应达到阈值锁定。
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "clear_user", Password: "wrong"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("failure after clear code=%v", status.Code(err))
	}
	if guard.locked["clear_user"] {
		t.Fatal("account should not be locked after cleared failure")
	}
}

// TestLoginUnknownUsernameUnifiedLock 验证未注册用户名与已注册账号同错误、同计数/锁定行为，避免枚举。
func TestLoginUnknownUsernameUnifiedLock(t *testing.T) {
	svc, r, _ := newTestService(t)
	ctx := context.Background()
	withGuard(t, svc, 3, false)
	if _, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "known_user", Password: "secret1"}); err != nil {
		t.Fatalf("register: %v", err)
	}

	_, knownErr := svc.Login(ctx, &accountv1.LoginRequest{Username: "known_user", Password: "bad"})
	if status.Code(knownErr) != codes.Unauthenticated {
		t.Fatalf("known wrong code=%v", status.Code(knownErr))
	}
	_, unknownErr := svc.Login(ctx, &accountv1.LoginRequest{Username: "ghost_user", Password: "bad"})
	if status.Code(unknownErr) != codes.Unauthenticated || status.Convert(knownErr).Message() != status.Convert(unknownErr).Message() {
		t.Fatalf("unknown should match known error: known=%v unknown=%v", knownErr, unknownErr)
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "ghost_user", Password: "bad"}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("unknown failure %d code=%v", i+2, status.Code(err))
		}
	}
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "ghost_user", Password: "bad"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("locked unknown code=%v want ResourceExhausted", status.Code(err))
	}
	if acc, err := r.FindByUsername(ctx, "ghost_user"); err != nil || acc != nil {
		t.Fatalf("unknown username should not create account: acc=%+v err=%v", acc, err)
	}
}

// TestLoginLockRedisFailureModes 验证 Redis 故障默认 fail-open 放行、fail-closed 配置拒绝登录。
func TestLoginLockRedisFailureModes(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	guard := withGuard(t, svc, 5, false)
	if _, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "redis_user", Password: "secret1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	guard.err = errors.New("redis down")
	// 默认 fail-open：锁定依赖不可用时正确密码仍可登录。
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "redis_user", Password: "secret1"}); err != nil {
		t.Fatalf("fail-open login: %v", err)
	}

	// fail-close：依赖不可用时拒绝登录并返回 Unavailable。
	withGuard(t, svc, 5, true).err = errors.New("redis down")
	if _, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "redis_user", Password: "secret1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("fail-closed login code=%v want Unavailable", status.Code(err))
	}
}

// TestAdminUnlockLoginValidation 验证解锁参数/不存在/未绑定账号/依赖故障的错误映射。
func TestAdminUnlockLoginValidation(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero player code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: 999}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}
	guest, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-unlock-guest"})
	if err != nil {
		t.Fatalf("guest login: %v", err)
	}
	if _, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: guest.GetPlayerId()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("guest unlock code=%v want FailedPrecondition", status.Code(err))
	}
	reg, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "unlock_down", Password: "secret1"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	withGuard(t, svc, 5, false).err = errors.New("redis down")
	if _, err := svc.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: reg.GetPlayerId()}); status.Code(err) != codes.Internal {
		t.Fatalf("unlock dependency error code=%v want Internal", status.Code(err))
	}
}

// TestLoginGuardKeysHashed 验证 Redis key 使用用户名哈希，不包含明文用户名。
func TestLoginGuardKeysHashed(t *testing.T) {
	failKey := loginFailKey("alice")
	lockKey := loginLockKey("alice")
	sum := sha256.Sum256([]byte("alice"))
	wantHash := hex.EncodeToString(sum[:])
	if failKey != loginFailKeyPrefix+wantHash+"}" || lockKey != loginLockKeyPrefix+wantHash+"}" {
		t.Fatalf("keys not derived from sha256: fail=%s lock=%s", failKey, lockKey)
	}
	if strings.Contains(failKey, "alice") || strings.Contains(lockKey, "alice") {
		t.Fatal("login guard keys must not contain plaintext username")
	}
	if loginFailKey("alice") == loginFailKey("Alice") {
		t.Fatal("hash should remain case-sensitive")
	}
}

// TestNormalizeAccountSecurityDefaults 验证未配置/非法配置回退默认安全策略。
func TestNormalizeAccountSecurityDefaults(t *testing.T) {
	sec := normalizeAccountSecurity(config.AccountSecurityConfig{})
	if sec.maxFailures != 5 || sec.failWindow != defaultLoginFailWindow || sec.lockTTL != defaultLoginLockDuration || sec.failClosed {
		t.Fatalf("defaults unexpected: %+v", sec)
	}
	custom := normalizeAccountSecurity(config.AccountSecurityConfig{
		MaxFailures: 2, FailWindowSeconds: 30, LockSeconds: 60, RedisFailClosed: true,
	})
	if custom.maxFailures != 2 || custom.failWindow.Seconds() != 30 || custom.lockTTL.Seconds() != 60 || !custom.failClosed {
		t.Fatalf("custom unexpected: %+v", custom)
	}
}

// TestLoginGuardKeysShareClusterSlot 验证失败计数与锁定 key 同槽，保证登录锁定 Lua 在 Cluster 下可用。
func TestLoginGuardKeysShareClusterSlot(t *testing.T) {
	failKey := loginFailKey("alice")
	lockKey := loginLockKey("alice")
	if !redisx.SameSlot(failKey, lockKey) {
		t.Fatalf("login guard keys must share slot: fail=%s slot=%d lock=%s slot=%d",
			failKey, redisx.HashSlot(failKey), lockKey, redisx.HashSlot(lockKey))
	}
}
