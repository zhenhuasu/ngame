package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/player/repo"
	"ngame/pkg/config"
)

func newProfileTestService(t *testing.T) (*Service, *repo.Repository, *time.Time) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "player.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	r := repo.New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	svc := New(r, nil, nil, nil, nil, config.CacheConfig{}, zap.NewNop())
	svc.now = func() time.Time { return now }
	return svc, r, &now
}

// TestUpdateProfileValidation 验证昵称/头像长度、控制字符、敏感词与空请求校验。
func TestUpdateProfileValidation(t *testing.T) {
	svc, _, _ := newProfileTestService(t)
	ctx := context.Background()
	cases := []struct {
		name string
		req  *playerv1.UpdateProfileRequest
	}{
		{"no fields", &playerv1.UpdateProfileRequest{PlayerId: 100}},
		{"short nickname", &playerv1.UpdateProfileRequest{PlayerId: 100, HasNickname: true, Nickname: " a "}},
		{"long nickname", &playerv1.UpdateProfileRequest{PlayerId: 100, HasNickname: true, Nickname: strings.Repeat("长", 17)}},
		{"control nickname", &playerv1.UpdateProfileRequest{PlayerId: 100, HasNickname: true, Nickname: "bad\x00name"}},
		{"sensitive nickname", &playerv1.UpdateProfileRequest{PlayerId: 100, HasNickname: true, Nickname: "管理员大人"}},
		{"avatar whitespace", &playerv1.UpdateProfileRequest{PlayerId: 100, HasAvatar: true, Avatar: "https://x/a b.png"}},
		{"avatar control", &playerv1.UpdateProfileRequest{PlayerId: 100, HasAvatar: true, Avatar: "https://x/\x01a.png"}},
		{"avatar too long", &playerv1.UpdateProfileRequest{PlayerId: 100, HasAvatar: true, Avatar: strings.Repeat("a", 256)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.UpdateProfile(ctx, tc.req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("code=%v want InvalidArgument (err=%v)", status.Code(err), err)
			}
		})
	}
}

// TestUpdateProfileCooldownAndPartialUpdate 验证昵称冷却、仅改头像/同昵称不占冷却、清空头像与缓存失效。
func TestUpdateProfileCooldownAndPartialUpdate(t *testing.T) {
	svc, r, nowPtr := newProfileTestService(t)
	ctx := context.Background()
	now := *nowPtr
	// 先读取一次资料建立缓存，验证修改后缓存被失效。
	if _, err := svc.GetProfile(ctx, &playerv1.GetProfileRequest{PlayerId: 100}); err != nil {
		t.Fatalf("initial profile: %v", err)
	}
	updated, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId:    100,
		HasNickname: true,
		Nickname:    "  勇者小明  ",
		HasAvatar:   true,
		Avatar:      "https://cdn.example.com/a.png",
	})
	if err != nil {
		t.Fatalf("update profile: %v", err)
	}
	if updated.GetNickname() != "勇者小明" || updated.GetAvatar() != "https://cdn.example.com/a.png" {
		t.Fatalf("updated profile unexpected: %+v", updated)
	}
	stored, err := r.GetPlayer(ctx, 100)
	if err != nil || stored == nil {
		t.Fatalf("get stored player: %+v err=%v", stored, err)
	}
	if stored.Nickname != "勇者小明" || stored.Avatar != "https://cdn.example.com/a.png" || stored.NicknameUpdatedAt != now.Unix() {
		t.Fatalf("stored profile unexpected: %+v", stored)
	}

	// 冷却期内修改为不同昵称应拒绝。
	changed := *nowPtr
	*nowPtr = changed.Add(time.Hour)
	if _, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId: 100, HasNickname: true, Nickname: "另一个昵称",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cooldown change code=%v want FailedPrecondition (err=%v)", status.Code(err), err)
	}
	// 冷却期内只改头像应允许，且不更新昵称冷却时间。
	avatarOnly, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId: 100, HasAvatar: true, Avatar: "https://cdn.example.com/b.png",
	})
	if err != nil {
		t.Fatalf("avatar only update: %v", err)
	}
	if avatarOnly.GetNickname() != "勇者小明" || avatarOnly.GetAvatar() != "https://cdn.example.com/b.png" {
		t.Fatalf("avatar only profile unexpected: %+v", avatarOnly)
	}
	stored, _ = r.GetPlayer(ctx, 100)
	if stored.NicknameUpdatedAt != now.Unix() {
		t.Fatalf("avatar only should not change nickname_updated_at: got=%d want=%d", stored.NicknameUpdatedAt, now.Unix())
	}
	// 传入相同昵称（实际未变化）不触发冷却检查，仍可修改头像。
	*nowPtr = changed.Add(2 * time.Hour)
	sameNick, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId: 100, HasNickname: true, Nickname: "勇者小明", HasAvatar: true, Avatar: "https://cdn.example.com/c.png",
	})
	if err != nil || sameNick.GetAvatar() != "https://cdn.example.com/c.png" {
		t.Fatalf("same nickname update: profile=%+v err=%v", sameNick, err)
	}
	stored, _ = r.GetPlayer(ctx, 100)
	if stored.NicknameUpdatedAt != now.Unix() {
		t.Fatalf("same nickname should not refresh cooldown: got=%d want=%d", stored.NicknameUpdatedAt, now.Unix())
	}
	// 冷却期未满（6d23h59m）仍拒绝。
	*nowPtr = now.Add(7*24*time.Hour - time.Second)
	if _, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId: 100, HasNickname: true, Nickname: "冷却结束",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("before cooldown end code=%v want FailedPrecondition", status.Code(err))
	}
	// 满 7 天后允许再次修改，并刷新冷却时间。
	*nowPtr = now.Add(7*24*time.Hour + time.Second)
	finalProfile, err := svc.UpdateProfile(ctx, &playerv1.UpdateProfileRequest{
		PlayerId: 100, HasNickname: true, Nickname: "冷却结束", HasAvatar: true, Avatar: "",
	})
	if err != nil {
		t.Fatalf("after cooldown update: %v", err)
	}
	if finalProfile.GetNickname() != "冷却结束" || finalProfile.GetAvatar() != "" {
		t.Fatalf("final profile unexpected: %+v", finalProfile)
	}
	stored, _ = r.GetPlayer(ctx, 100)
	if stored.NicknameUpdatedAt != nowPtr.Unix() {
		t.Fatalf("cooldown not refreshed: got=%d want=%d", stored.NicknameUpdatedAt, nowPtr.Unix())
	}
	// 再次通过 GetProfile 读取应命中最新数据（缓存已失效）。
	got, err := svc.GetProfile(ctx, &playerv1.GetProfileRequest{PlayerId: 100})
	if err != nil || got.GetNickname() != "冷却结束" {
		t.Fatalf("profile cache not invalidated: %+v err=%v", got, err)
	}
}
