package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	playerv1 "ngame/api/gen/go/player/v1"
)

const (
	// nicknameMinRunes/nicknameMaxRunes 限制昵称长度（按字符而非字节，兼容中文）。
	nicknameMinRunes = 2
	nicknameMaxRunes = 16
	// avatarMaxRunes 与 player.avatar VARCHAR(255) 对齐。
	avatarMaxRunes = 255
	// nicknameCooldown 是两次实际昵称修改之间的最小间隔，仅改头像不占用冷却。
	nicknameCooldown = 7 * 24 * time.Hour
)

// sensitiveWords 是昵称基础敏感词表（小写匹配子串）。
// 作为内置兜底规则不依赖外部配置；后续可迁移到配置服务做热更新与更完整词库。
var sensitiveWords = []string{
	"管理员", "官方", "客服", "外挂", "作弊", "代充", "刷钻", "赌博", "色情",
	"admin", "fuck", "shit", "bitch",
}

// UpdateProfile 修改玩家昵称与头像。
//
// 昵称：trim 后 2~16 个字符、禁止控制字符与敏感词；仅当昵称实际变化时检查 7 天冷却并记录变更时间。
// 头像：≤255 字符、禁止控制字符与空白，允许空字符串清空。
// 修改成功后失效资料缓存并返回叠加钱包余额后的最新资料。
func (s *Service) UpdateProfile(ctx context.Context, req *playerv1.UpdateProfileRequest) (*playerv1.PlayerProfile, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	if !req.GetHasNickname() && !req.GetHasAvatar() {
		return nil, status.Error(codes.InvalidArgument, "nickname or avatar required")
	}
	var newNickname string
	if req.GetHasNickname() {
		nick, err := validateNickname(req.GetNickname())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		newNickname = nick
	}
	if req.GetHasAvatar() {
		if err := validateAvatar(req.GetAvatar()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	p, err := s.ensurePlayer(ctx, playerID)
	if err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}
	now := s.nowTime()
	updates := make(map[string]any, 4)
	if req.GetHasNickname() && newNickname != p.Nickname {
		if p.NicknameUpdatedAt > 0 {
			elapsed := now.Unix() - p.NicknameUpdatedAt
			if elapsed < int64(nicknameCooldown/time.Second) {
				return nil, status.Error(codes.FailedPrecondition, "nickname can only be changed once every 7 days")
			}
		}
		updates["nickname"] = newNickname
		updates["nickname_updated_at"] = now.Unix()
	}
	if req.GetHasAvatar() && req.GetAvatar() != p.Avatar {
		updates["avatar"] = req.GetAvatar()
	}
	if len(updates) > 0 {
		updates["updated_at"] = now
		if err := s.repo.UpdateProfile(ctx, playerID, updates); err != nil {
			s.logger.Error("update profile",
				zap.Int64("player_id", playerID), zap.Error(err))
			return nil, status.Error(codes.Internal, "update profile failed")
		}
		_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	}
	return s.GetProfile(ctx, &playerv1.GetProfileRequest{PlayerId: playerID})
}

// validateNickname 校验并返回 trim 后的昵称。
func validateNickname(raw string) (string, error) {
	nick := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(nick)
	if n < nicknameMinRunes || n > nicknameMaxRunes {
		return "", fmt.Errorf("nickname must be %d-%d characters", nicknameMinRunes, nicknameMaxRunes)
	}
	for _, r := range nick {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("nickname contains control characters")
		}
	}
	lower := strings.ToLower(nick)
	for _, word := range sensitiveWords {
		if strings.Contains(lower, word) {
			return "", fmt.Errorf("nickname contains sensitive words")
		}
	}
	return nick, nil
}

// validateAvatar 校验头像标识（URL/资源 ID）：长度受限且不允许控制字符与空白。
func validateAvatar(avatar string) error {
	if avatar == "" {
		return nil
	}
	if utf8.RuneCountInString(avatar) > avatarMaxRunes {
		return fmt.Errorf("avatar must be at most %d characters", avatarMaxRunes)
	}
	for _, r := range avatar {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("avatar contains invalid characters")
		}
	}
	return nil
}
