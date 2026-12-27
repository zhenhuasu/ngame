package service

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/internal/account/model"
	"ngame/internal/account/repo"
	"ngame/pkg/auth"
	"ngame/pkg/config"
	"ngame/pkg/idgen"
)

func newTestService(t *testing.T) (*Service, *repo.Repository, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "account.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := New(r, idgen.NewSnowflake(1),
		config.JWTConfig{Secret: "test-secret", ExpireHours: 1}, "local", nil, nil, zap.NewNop())
	return svc, r, db
}

// TestBindAccountAndLogin 验证游客绑定成功、保留 device_id、重复绑定/用户名冲突与正式账号登录。
func TestBindAccountAndLogin(t *testing.T) {
	svc, r, _ := newTestService(t)
	ctx := context.Background()

	guest, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-bind"})
	if err != nil {
		t.Fatalf("guest login: %v", err)
	}
	claims, err := auth.Parse("test-secret", guest.GetToken())
	if err != nil || claims.PlayerID != guest.GetPlayerId() || claims.SessionVersion != 1 {
		t.Fatalf("guest token claims unexpected: claims=%+v err=%v", claims, err)
	}
	if _, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: guest.GetPlayerId(), Username: "ab", Password: "secret1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short username code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: guest.GetPlayerId(), Username: "smoke_bind_1", Password: "short",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("short password code=%v want InvalidArgument", status.Code(err))
	}
	bound, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: guest.GetPlayerId(), Username: "smoke_bind_1", Password: "secret1",
	})
	if err != nil || bound.GetPlayerId() != guest.GetPlayerId() || bound.GetUsername() != "smoke_bind_1" {
		t.Fatalf("bind account: reply=%+v err=%v", bound, err)
	}
	acc, err := r.FindByUsername(ctx, "smoke_bind_1")
	if err != nil || acc == nil || acc.ID != guest.GetPlayerId() || acc.DeviceID == nil || *acc.DeviceID != "dev-bind" {
		t.Fatalf("bound account persisted unexpected: acc=%+v err=%v", acc, err)
	}
	// 已绑定后再次绑定被拒绝。
	if _, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: guest.GetPlayerId(), Username: "another_name", Password: "secret1",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("rebind code=%v want FailedPrecondition", status.Code(err))
	}
	// 另一游客绑定相同用户名返回 AlreadyExists。
	guest2, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-bind-2"})
	if err != nil {
		t.Fatalf("guest2 login: %v", err)
	}
	if _, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: guest2.GetPlayerId(), Username: "smoke_bind_1", Password: "secret1",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate username code=%v want AlreadyExists", status.Code(err))
	}
	// 正式账号（注册时直接有用户名）不允许再绑定。
	reg, err := svc.Register(ctx, &accountv1.RegisterRequest{Username: "formal_user", Password: "secret1"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.BindAccount(ctx, &accountv1.BindAccountRequest{
		PlayerId: reg.GetPlayerId(), Username: "formal_bind", Password: "secret1",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("bind formal account code=%v want FailedPrecondition", status.Code(err))
	}
	// 绑定后可用新账号密码登录，player_id 保持不变（不合并/不迁移）。
	login, err := svc.Login(ctx, &accountv1.LoginRequest{Username: "smoke_bind_1", Password: "secret1"})
	if err != nil || login.GetPlayerId() != guest.GetPlayerId() {
		t.Fatalf("login bound account: reply=%+v err=%v", login, err)
	}
}

// TestLogoutInvalidatesOldSessionVersion 验证登出递增 session_version、旧 token 版本落后、再登录使用新版本。
func TestLogoutInvalidatesOldSessionVersion(t *testing.T) {
	svc, _, db := newTestService(t)
	ctx := context.Background()
	login, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-logout"})
	if err != nil {
		t.Fatalf("guest login: %v", err)
	}
	playerID := login.GetPlayerId()
	oldClaims, err := auth.Parse("test-secret", login.GetToken())
	if err != nil || oldClaims.SessionVersion != 1 {
		t.Fatalf("old token claims unexpected: claims=%+v err=%v", oldClaims, err)
	}
	sess, err := svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil || !sess.GetExists() || sess.GetSessionVersion() != 1 || sess.GetStatus() != 0 {
		t.Fatalf("initial session unexpected: %+v err=%v", sess, err)
	}
	out, err := svc.Logout(ctx, &accountv1.LogoutRequest{PlayerId: playerID})
	if err != nil || !out.GetOk() || out.GetSessionVersion() != 2 {
		t.Fatalf("logout: reply=%+v err=%v", out, err)
	}
	sess, err = svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil || sess.GetSessionVersion() != 2 {
		t.Fatalf("session after logout unexpected: %+v err=%v", sess, err)
	}
	// 旧 token 的 sv 仍为 1，与新版本 2 不一致；重新登录应签发 sv=2。
	relogin, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-logout"})
	if err != nil || relogin.GetPlayerId() != playerID {
		t.Fatalf("relogin: reply=%+v err=%v", relogin, err)
	}
	newClaims, err := auth.Parse("test-secret", relogin.GetToken())
	if err != nil || newClaims.SessionVersion != 2 {
		t.Fatalf("relogin token claims unexpected: claims=%+v err=%v", newClaims, err)
	}
	if _, err := svc.Logout(ctx, &accountv1.LogoutRequest{PlayerId: 999999}); status.Code(err) != codes.NotFound {
		t.Fatalf("logout missing account code=%v want NotFound", status.Code(err))
	}
	missing, err := svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: 999999})
	if err != nil || missing.GetExists() {
		t.Fatalf("session missing account unexpected: %+v err=%v", missing, err)
	}
	// 封禁状态通过 GetSession 暴露，并在登录时拒绝。
	if err := db.Model(&model.Account{}).Where("id = ?", playerID).Update("status", 1).Error; err != nil {
		t.Fatalf("ban account: %v", err)
	}
	sess, err = svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil || sess.GetStatus() != 1 {
		t.Fatalf("banned session unexpected: %+v err=%v", sess, err)
	}
	if _, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-logout"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("banned guest login code=%v want PermissionDenied", status.Code(err))
	}
}

// TestAdminSetStatusAndMute 验证管理端封禁/解封与会话版本、禁言截止时间的交互语义：
// 仅状态实际变化才递增 session_version；禁言按服务端当前时间计算截止时间且不递增会话版本；
// 非法参数返回 InvalidArgument，不存在账号返回 NotFound，重复解除禁言保持幂等。
func TestAdminSetStatusAndMute(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	guest, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-admin"})
	if err != nil {
		t.Fatalf("guest login: %v", err)
	}
	playerID := guest.GetPlayerId()

	if _, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: 0, Status: 1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero player_id code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: playerID, Status: 2}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid status code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: 999999, Status: 1}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing account code=%v want NotFound", status.Code(err))
	}

	ban, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: playerID, Status: 1})
	if err != nil || ban.GetStatus() != 1 || ban.GetSessionVersion() != 2 || !ban.GetChanged() || !ban.GetExists() {
		t.Fatalf("ban unexpected: reply=%+v err=%v", ban, err)
	}
	// 重复封禁必须幂等，不再次递增 session_version。
	banAgain, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: playerID, Status: 1})
	if err != nil || banAgain.GetStatus() != 1 || banAgain.GetSessionVersion() != 2 || banAgain.GetChanged() {
		t.Fatalf("repeat ban unexpected: reply=%+v err=%v", banAgain, err)
	}
	sess, err := svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil || sess.GetStatus() != 1 || sess.GetSessionVersion() != 2 {
		t.Fatalf("session after ban unexpected: %+v err=%v", sess, err)
	}
	if _, err := svc.GuestLogin(ctx, &accountv1.GuestLoginRequest{DeviceId: "dev-admin"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("banned login code=%v want PermissionDenied", status.Code(err))
	}
	unban, err := svc.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{PlayerId: playerID, Status: 0})
	if err != nil || unban.GetStatus() != 0 || unban.GetSessionVersion() != 3 || !unban.GetChanged() {
		t.Fatalf("unban unexpected: reply=%+v err=%v", unban, err)
	}

	if _, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: playerID, DurationSeconds: -1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative mute duration code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: playerID, DurationSeconds: maxMuteDurationSeconds + 1}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversize mute duration code=%v want InvalidArgument", status.Code(err))
	}
	if _, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: 999999, DurationSeconds: 60}); status.Code(err) != codes.NotFound {
		t.Fatalf("mute missing account code=%v want NotFound", status.Code(err))
	}
	now := time.Now().Unix()
	mute, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: playerID, DurationSeconds: 60})
	if err != nil || mute.GetMuteUntil() < now+58 || mute.GetMuteUntil() > now+62 ||
		mute.GetSessionVersion() != 3 || !mute.GetChanged() {
		t.Fatalf("mute unexpected: now=%d reply=%+v err=%v", now, mute, err)
	}
	// 禁言不递增会话版本，GetSession 应返回最新 mute_until。
	sess, err = svc.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID})
	if err != nil || sess.GetMuteUntil() != mute.GetMuteUntil() || sess.GetSessionVersion() != 3 {
		t.Fatalf("session after mute unexpected: %+v err=%v", sess, err)
	}
	clear, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: playerID, DurationSeconds: 0})
	if err != nil || clear.GetMuteUntil() != 0 || !clear.GetChanged() || clear.GetSessionVersion() != 3 {
		t.Fatalf("clear mute unexpected: reply=%+v err=%v", clear, err)
	}
	clearAgain, err := svc.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{PlayerId: playerID, DurationSeconds: 0})
	if err != nil || clearAgain.GetMuteUntil() != 0 || clearAgain.GetChanged() {
		t.Fatalf("repeat clear mute unexpected: reply=%+v err=%v", clearAgain, err)
	}
}
