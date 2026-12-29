package service

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
)

// maxMuteDurationSeconds 与 account 服务保持一致，限制 GM 单次禁言最长 365 天。
const maxMuteDurationSeconds int64 = 365 * 24 * 3600

// BanAccount 封禁账号；状态变化时账号服务会递增 session_version 并使旧 token 失效。
func (s *Service) BanAccount(ctx context.Context, req *adminv1.BanAccountRequest) (*adminv1.AccountControlReply, error) {
	return s.setStatus(ctx, req.GetAudit(), req.GetPlayerId(), 1, "ban_account")
}

// UnbanAccount 解封账号；同样递增会话版本提示客户端重新登录。
func (s *Service) UnbanAccount(ctx context.Context, req *adminv1.UnbanAccountRequest) (*adminv1.AccountControlReply, error) {
	return s.setStatus(ctx, req.GetAudit(), req.GetPlayerId(), 0, "unban_account")
}

// setStatus 统一封禁/解封编排与审计，重复设置同一状态由账号服务幂等处理。
func (s *Service) setStatus(ctx context.Context, meta *adminv1.AuditMeta, playerID int64, value int32,
	action string) (*adminv1.AccountControlReply, error) {
	params := map[string]any{"status": value}
	if err := s.authorizeMeta(ctx, meta, permPlayerAccount); err != nil {
		s.recordAction(ctx, meta, action, "player", playerID, params, err)
		return nil, err
	}
	if playerID <= 0 {
		err := status.Error(codes.InvalidArgument, "player_id required")
		s.recordAction(ctx, meta, action, "player", playerID, params, err)
		return nil, err
	}
	if s.account == nil {
		err := status.Error(codes.Unavailable, "account service unavailable")
		s.recordAction(ctx, meta, action, "player", playerID, params, err)
		return nil, err
	}
	sess, err := s.account.AdminSetStatus(ctx, &accountv1.AdminSetStatusRequest{
		PlayerId: playerID,
		Status:   value,
	})
	if err != nil {
		err = wrapDownstream("set account status", err)
		s.recordAction(ctx, meta, action, "player", playerID, params, err)
		return nil, err
	}
	if !sess.GetExists() {
		err := status.Error(codes.NotFound, "account not found")
		s.recordAction(ctx, meta, action, "player", playerID, params, err)
		return nil, err
	}
	s.recordAction(ctx, meta, action, "player", playerID, params, nil)
	return &adminv1.AccountControlReply{State: accountState(sess), Changed: sess.GetChanged()}, nil
}

// KickAccount 踢玩家下线：复用 Logout 递增 session_version 并清理会话缓存。
func (s *Service) KickAccount(ctx context.Context, req *adminv1.KickAccountRequest) (*adminv1.AccountControlReply, error) {
	playerID := req.GetPlayerId()
	if err := s.authorizeMeta(ctx, req.GetAudit(), permPlayerAccount); err != nil {
		s.recordAction(ctx, req.GetAudit(), "kick_account", "player", playerID, map[string]any{}, err)
		return nil, err
	}
	if playerID <= 0 {
		err := status.Error(codes.InvalidArgument, "player_id required")
		s.recordAction(ctx, req.GetAudit(), "kick_account", "player", playerID, map[string]any{}, err)
		return nil, err
	}
	if s.account == nil {
		err := status.Error(codes.Unavailable, "account service unavailable")
		s.recordAction(ctx, req.GetAudit(), "kick_account", "player", playerID, map[string]any{}, err)
		return nil, err
	}
	logout, err := s.account.Logout(ctx, &accountv1.LogoutRequest{PlayerId: playerID})
	if err != nil {
		err = wrapDownstream("kick account", err)
		s.recordAction(ctx, req.GetAudit(), "kick_account", "player", playerID, map[string]any{}, err)
		return nil, err
	}
	state := &adminv1.AccountState{
		PlayerId:       playerID,
		SessionVersion: normalizeSessionVersion(logout.GetSessionVersion()),
		Exists:         true,
	}
	// 登出已成功时，补充查询仅用于回填状态/禁言时间；查询失败不能把已生效的踢下线回报为失败，
	// 否则调用方重试会再次递增 session_version。
	if sess, qerr := s.account.GetSession(ctx, &accountv1.GetSessionRequest{PlayerId: playerID}); qerr == nil && sess.GetExists() {
		state = accountState(sess)
	}
	s.recordAction(ctx, req.GetAudit(), "kick_account", "player", playerID, map[string]any{}, nil)
	return &adminv1.AccountControlReply{State: state, Changed: true}, nil
}

// MuteAccount 设置或解除禁言（duration_seconds=0 解除），不强制玩家下线。
func (s *Service) MuteAccount(ctx context.Context, req *adminv1.MuteAccountRequest) (*adminv1.AccountControlReply, error) {
	playerID := req.GetPlayerId()
	duration := req.GetDurationSeconds()
	params := map[string]any{"duration_seconds": duration}
	if err := s.authorizeMeta(ctx, req.GetAudit(), permPlayerAccount); err != nil {
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	if playerID <= 0 {
		err := status.Error(codes.InvalidArgument, "player_id required")
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	if duration < 0 || duration > maxMuteDurationSeconds {
		err := status.Error(codes.InvalidArgument, "duration_seconds out of range")
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	if s.account == nil {
		err := status.Error(codes.Unavailable, "account service unavailable")
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	sess, err := s.account.AdminSetMute(ctx, &accountv1.AdminSetMuteRequest{
		PlayerId:        playerID,
		DurationSeconds: duration,
	})
	if err != nil {
		err = wrapDownstream("set account mute", err)
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	if !sess.GetExists() {
		err := status.Error(codes.NotFound, "account not found")
		s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, err)
		return nil, err
	}
	s.recordAction(ctx, req.GetAudit(), "mute_account", "player", playerID, params, nil)
	return &adminv1.AccountControlReply{State: accountState(sess), Changed: sess.GetChanged()}, nil
}

// UnlockLogin 解除账号登录失败锁定；复用 player:account 权限并写入审计。
//
// 解锁按 player_id 透传 account 服务，由账号服务查找用户名清理 Redis 失败计数与锁定标记；
// 重复解锁幂等返回 ok，was_locked 仅用于审计判断是否实际解除锁定。
func (s *Service) UnlockLogin(ctx context.Context, req *adminv1.UnlockLoginRequest) (*adminv1.UnlockLoginReply, error) {
	meta := req.GetAudit()
	playerID := req.GetPlayerId()
	params := map[string]any{}
	if err := s.authorizeMeta(ctx, meta, permPlayerAccount); err != nil {
		s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, err)
		return nil, err
	}
	if playerID <= 0 {
		err := status.Error(codes.InvalidArgument, "player_id required")
		s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, err)
		return nil, err
	}
	if s.account == nil {
		err := status.Error(codes.Unavailable, "account service unavailable")
		s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, err)
		return nil, err
	}
	reply, err := s.account.AdminUnlockLogin(ctx, &accountv1.AdminUnlockLoginRequest{PlayerId: playerID})
	if err != nil {
		err = wrapDownstream("unlock login", err)
		s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, err)
		return nil, err
	}
	if !reply.GetOk() {
		err := status.Error(codes.FailedPrecondition, "unlock login failed")
		s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, err)
		return nil, err
	}
	if reply.GetWasLocked() {
		params["was_locked"] = true
	}
	s.recordAction(ctx, meta, "unlock_login", "player", playerID, params, nil)
	return &adminv1.UnlockLoginReply{
		Ok: true, PlayerId: playerID, Username: reply.GetUsername(), WasLocked: reply.GetWasLocked(),
	}, nil
}

// accountState 将 account 服务会话信息转换为管理端账号状态结构。
func accountState(sess *accountv1.SessionInfo) *adminv1.AccountState {
	return &adminv1.AccountState{
		PlayerId:       sess.GetPlayerId(),
		Status:         sess.GetStatus(),
		SessionVersion: normalizeSessionVersion(sess.GetSessionVersion()),
		MuteUntil:      sess.GetMuteUntil(),
		Exists:         sess.GetExists(),
	}
}
