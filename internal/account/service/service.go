// Package service 实现 account 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/internal/account/model"
	"ngame/internal/account/repo"
	"ngame/pkg/auth"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/idgen"
)

const (
	// sessionCachePrefix 是网关会话校验使用的 Redis 缓存 key 前缀。
	// 登出时主动删除它，让其他网关实例在本地缓存过期后立刻回源拿到新版本。
	sessionCachePrefix = "account:session:"
	// maxMuteDurationSeconds 限制 GM 单次禁言最长 365 天，避免传入超大时长造成事实上的永久禁言或时间溢出。
	maxMuteDurationSeconds int64 = 365 * 24 * 3600
)

// Service 实现 account.v1.Account 服务。
type Service struct {
	accountv1.UnimplementedAccountServer

	repo   *repo.Repository
	ids    *idgen.Snowflake
	rdb    redis.UniversalClient
	jwtCfg config.JWTConfig
	region string
	mq     broker.Broker
	logger *zap.Logger

	// security 是归一化后的登录失败锁定策略；guard 为 nil 时（未配置 Redis）跳过锁定校验。
	security accountSecurity
	guard    loginGuard
}

// New 构造 account 服务。region 会写入签发的 JWT，供网关/后端做多 Region 路由。
// mq 可为 nil（单测或未配置消息中间件时跳过登录事件发布）；
// rdb 可为 nil（单测或未配置 Redis 时跳过期缓存清理）。
func New(r *repo.Repository, ids *idgen.Snowflake, jwtCfg config.JWTConfig, region string, mq broker.Broker, rdb redis.UniversalClient, logger *zap.Logger, opts ...Option) *Service {
	options := &Options{}
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	security := normalizeAccountSecurity(options.Security)
	if logger == nil {
		logger = zap.NewNop()
	}
	var guard loginGuard
	if rdb != nil {
		guard = newRedisLoginGuard(rdb, security)
	}
	return &Service{
		repo: r, ids: ids, jwtCfg: jwtCfg, region: region, mq: mq, rdb: rdb, logger: logger,
		security: security, guard: guard,
	}
}

// GuestLogin 游客登录：按设备号查找或创建账号，返回 JWT。
func (s *Service) GuestLogin(ctx context.Context, req *accountv1.GuestLoginRequest) (*accountv1.LoginReply, error) {
	deviceID := strings.TrimSpace(req.GetDeviceId())
	if deviceID == "" {
		return nil, status.Error(codes.InvalidArgument, "device_id required")
	}
	acc, err := s.repo.FindByDeviceID(ctx, deviceID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if acc == nil {
		acc = &model.Account{ID: s.ids.Next(), DeviceID: &deviceID, SessionVersion: 1}
		if err := s.repo.Create(ctx, acc); err != nil {
			// 并发下同设备可能同时创建，冲突后回查一次即可
			acc, err = s.repo.FindByDeviceID(ctx, deviceID)
			if err != nil || acc == nil {
				return nil, errs.Internal(ctx, s.logger, "create account failed", err)
			}
		}
	}
	if acc.Status != 0 {
		return nil, status.Error(codes.PermissionDenied, "account banned")
	}
	reply, err := s.loginReply(ctx, acc)
	if err != nil {
		return nil, err
	}
	s.publishLogin(ctx, acc.ID)
	return reply, nil
}

// Register 用户名密码注册。
func (s *Service) Register(ctx context.Context, req *accountv1.RegisterRequest) (*accountv1.RegisterReply, error) {
	username := strings.TrimSpace(req.GetUsername())
	if len(username) < 3 {
		return nil, status.Error(codes.InvalidArgument, "username too short")
	}
	if len(req.GetPassword()) < 6 {
		return nil, status.Error(codes.InvalidArgument, "password too short")
	}
	existing, err := s.repo.FindByUsername(ctx, username)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if existing != nil {
		return nil, status.Error(codes.AlreadyExists, "username taken")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.GetPassword()), bcrypt.DefaultCost)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "hash password failed", err)
	}
	u := username
	acc := &model.Account{
		ID:             s.ids.Next(),
		Username:       &u,
		PasswordHash:   string(hash),
		SessionVersion: 1,
	}
	if err := s.repo.Create(ctx, acc); err != nil {
		return nil, errs.Internal(ctx, s.logger, "create account failed", err)
	}
	return &accountv1.RegisterReply{PlayerId: acc.ID}, nil
}

// Login 用户名密码登录。
//
// 在查询账号前先检查账号级失败锁定，密码校验失败按用户名哈希计数并在达到阈值后临时锁定；
// 未注册用户名与密码错误走同一计数/错误提示，避免通过锁定行为枚举账号。
func (s *Service) Login(ctx context.Context, req *accountv1.LoginRequest) (*accountv1.LoginReply, error) {
	username := strings.TrimSpace(req.GetUsername())
	if err := s.checkLoginLocked(ctx, username); err != nil {
		return nil, err
	}
	acc, err := s.repo.FindByUsername(ctx, username)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	// 用户不存在与密码错误返回同一提示，避免账号枚举
	if acc == nil || bcrypt.CompareHashAndPassword([]byte(acc.PasswordHash), []byte(req.GetPassword())) != nil {
		s.recordLoginFailure(ctx, username)
		return nil, status.Error(codes.Unauthenticated, "invalid username or password")
	}
	if acc.Status != 0 {
		return nil, status.Error(codes.PermissionDenied, "account banned")
	}
	s.clearLoginFailures(ctx, username)
	reply, err := s.loginReply(ctx, acc)
	if err != nil {
		return nil, err
	}
	s.publishLogin(ctx, acc.ID)
	return reply, nil
}

// Logout 递增账号会话版本，使此前签发的全部 JWT 失效（多端下线）。
// 同时尽力删除网关共享的会话缓存，缓存删除失败不影响登出结果，最多等待本地 TTL 过期。
func (s *Service) Logout(ctx context.Context, req *accountv1.LogoutRequest) (*accountv1.LogoutReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	version, found, err := s.repo.IncrementSessionVersion(ctx, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "logout failed", err)
	}
	if !found {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if s.rdb != nil {
		if err := s.rdb.Del(ctx, sessionCacheKey(playerID)).Err(); err != nil {
			s.logger.Warn("delete session cache failed",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
	}
	return &accountv1.LogoutReply{Ok: true, SessionVersion: version}, nil
}

// GetSession 返回账号当前会话版本与封禁状态，供网关缓存校验。
func (s *Service) GetSession(ctx context.Context, req *accountv1.GetSessionRequest) (*accountv1.SessionInfo, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	acc, err := s.repo.GetByID(ctx, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if acc == nil {
		return &accountv1.SessionInfo{PlayerId: playerID, Exists: false}, nil
	}
	version := acc.SessionVersion
	if version <= 0 {
		version = 1
	}
	return &accountv1.SessionInfo{
		PlayerId:       playerID,
		SessionVersion: version,
		Status:         int32(acc.Status),
		Exists:         true,
		MuteUntil:      acc.MuteUntil,
	}, nil
}

// AdminSetStatus 管理端设置账号封禁状态；状态变化时递增会话版本并清理网关共享会话缓存。
//
// 封禁会立即使旧 token 失效（session_version 递增）；解封同样递增版本，提示客户端重新登录，
// 避免复用封禁前旧 token。重复设置同一状态幂等返回当前状态且不递增版本。
func (s *Service) AdminSetStatus(ctx context.Context, req *accountv1.AdminSetStatusRequest) (*accountv1.SessionInfo, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	if req.GetStatus() != 0 && req.GetStatus() != 1 {
		return nil, status.Error(codes.InvalidArgument, "status must be 0 or 1")
	}
	acc, changed, err := s.repo.AdminSetStatus(ctx, playerID, int8(req.GetStatus()))
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "update account status failed", err)
	}
	if acc == nil {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if changed {
		s.invalidateSessionCache(ctx, playerID)
	}
	return sessionInfo(acc, changed), nil
}

// AdminSetMute 管理端设置或解除禁言。
//
// duration_seconds=0 表示解除禁言；大于 0 时按服务端当前时间计算 mute_until。
// 禁言不递增会话版本（不强制登出），但会清理共享会话缓存，让网关/聊天后续读取到新禁言时间。
func (s *Service) AdminSetMute(ctx context.Context, req *accountv1.AdminSetMuteRequest) (*accountv1.SessionInfo, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	duration := req.GetDurationSeconds()
	if duration < 0 {
		return nil, status.Error(codes.InvalidArgument, "duration_seconds must be non-negative")
	}
	if duration > maxMuteDurationSeconds {
		return nil, status.Error(codes.InvalidArgument, "duration_seconds too large")
	}
	var muteUntil int64
	if duration > 0 {
		muteUntil = time.Now().Add(time.Duration(duration) * time.Second).Unix()
	}
	acc, changed, err := s.repo.AdminSetMute(ctx, playerID, muteUntil)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "update mute status failed", err)
	}
	if acc == nil {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if changed {
		s.invalidateSessionCache(ctx, playerID)
	}
	return sessionInfo(acc, changed), nil
}

// AdminUnlockLogin 管理端按玩家 ID 解除登录失败锁定。
//
// 先按 player_id 查询账号用户名再清理 Redis 计数/锁定标记，不暴露用户名枚举接口；
// 账号不存在返回 NotFound，未绑定用户名的游客账号返回 FailedPrecondition（其无密码登录路径）。
func (s *Service) AdminUnlockLogin(ctx context.Context, req *accountv1.AdminUnlockLoginRequest) (*accountv1.AdminUnlockLoginReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	acc, err := s.repo.GetByID(ctx, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if acc == nil {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if acc.Username == nil || strings.TrimSpace(*acc.Username) == "" {
		return nil, status.Error(codes.FailedPrecondition, "account has no username")
	}
	username := strings.TrimSpace(*acc.Username)
	var wasLocked bool
	if s.guard != nil {
		wasLocked, err = s.guard.Unlock(ctx, username)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "unlock login failed", err)
		}
	}
	return &accountv1.AdminUnlockLoginReply{
		Ok: true, PlayerId: playerID, Username: username, WasLocked: wasLocked,
	}, nil
}

// invalidateSessionCache 尽力删除网关共享会话缓存；失败只记录日志，最多等待缓存 TTL 自然过期。
func (s *Service) invalidateSessionCache(ctx context.Context, playerID int64) {
	if s.rdb == nil {
		return
	}
	if err := s.rdb.Del(ctx, sessionCacheKey(playerID)).Err(); err != nil {
		s.logger.Warn("delete session cache failed",
			zap.Int64("player_id", playerID), zap.Error(err))
	}
}

// sessionInfo 将持久化账号转换为内部会话信息，兼容旧库 session_version<=0 按 1 处理。
func sessionInfo(acc *model.Account, changed bool) *accountv1.SessionInfo {
	version := acc.SessionVersion
	if version <= 0 {
		version = 1
	}
	return &accountv1.SessionInfo{
		PlayerId:       acc.ID,
		SessionVersion: version,
		Status:         int32(acc.Status),
		Exists:         true,
		MuteUntil:      acc.MuteUntil,
		Changed:        changed,
	}
}

// BindAccount 将未绑定用户名的游客账号绑定为正式账号。
//
// 仅允许游客态且未绑定用户名的账号；写入用户名/密码并保留 device_id。
// 不做跨账号合并，避免资金/进度迁移风险；用户名冲突返回 AlreadyExists，
// 已绑定或非游客账号返回 FailedPrecondition。
func (s *Service) BindAccount(ctx context.Context, req *accountv1.BindAccountRequest) (*accountv1.BindAccountReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	username := strings.TrimSpace(req.GetUsername())
	if len(username) < 3 || len(username) > 64 {
		return nil, status.Error(codes.InvalidArgument, "username must be 3-64 chars")
	}
	password := req.GetPassword()
	// bcrypt 只处理前 72 字节，过长密码直接拒绝，避免注册/登录行为不一致。
	if len(password) < 6 || len(password) > 72 {
		return nil, status.Error(codes.InvalidArgument, "password must be 6-72 bytes")
	}
	acc, err := s.repo.GetByID(ctx, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if acc == nil {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if acc.Status != 0 {
		return nil, status.Error(codes.PermissionDenied, "account banned")
	}
	if acc.DeviceID == nil || (acc.Username != nil && strings.TrimSpace(*acc.Username) != "") {
		return nil, status.Error(codes.FailedPrecondition, "account already bound")
	}
	existing, err := s.repo.FindByUsername(ctx, username)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query account failed", err)
	}
	if existing != nil {
		return nil, status.Error(codes.AlreadyExists, "username taken")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "hash password failed", err)
	}
	if err := s.repo.BindAccount(ctx, playerID, username, string(hash)); err != nil {
		switch {
		case errors.Is(err, repo.ErrAccountNotFound):
			return nil, status.Error(codes.NotFound, "account not found")
		case errors.Is(err, repo.ErrAccountAlreadyBound):
			return nil, status.Error(codes.FailedPrecondition, "account already bound")
		default:
			// 并发绑定可能撞用户名唯一索引：回查用户名区分冲突与其它数据库错误。
			if found, qerr := s.repo.FindByUsername(ctx, username); qerr == nil && found != nil && found.ID != playerID {
				return nil, status.Error(codes.AlreadyExists, "username taken")
			}
			return nil, errs.Internal(ctx, s.logger, "bind account failed", err)
		}
	}
	return &accountv1.BindAccountReply{PlayerId: playerID, Username: username}, nil
}

// publishLogin 发布登录成功事件；消息中间件异常只记录日志，不阻断登录主链路。
func (s *Service) publishLogin(ctx context.Context, playerID int64) {
	if s.mq == nil {
		return
	}
	now := time.Now()
	evt := event.PlayerLogin{
		EventID:  fmt.Sprintf("player:login:%d:%d", playerID, now.UnixNano()),
		PlayerID: playerID,
		LoginAt:  now.Unix(),
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		s.logger.Error("marshal player.login", zap.Int64("player_id", playerID), zap.Error(err))
		return
	}
	if err := s.mq.Publish(ctx, event.SubjectPlayerLogin, strconv.FormatInt(playerID, 10), payload); err != nil {
		s.logger.Warn("publish player.login failed", zap.Int64("player_id", playerID), zap.Error(err))
	}
}

// loginReply 使用账号当前会话版本签发 JWT，登出后旧版本 token 校验将失败。
func (s *Service) loginReply(ctx context.Context, acc *model.Account) (*accountv1.LoginReply, error) {
	ttl := time.Duration(s.jwtCfg.ExpireHours) * time.Hour
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	version := acc.SessionVersion
	if version <= 0 {
		version = 1
	}
	token, err := auth.SignWithSession(s.jwtCfg.Secret, acc.ID, s.region, version, ttl)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "sign token failed", err)
	}
	return &accountv1.LoginReply{Token: token, PlayerId: acc.ID}, nil
}

// sessionCacheKey 构造网关共享会话缓存 key。
func sessionCacheKey(playerID int64) string {
	return sessionCachePrefix + strconv.FormatInt(playerID, 10)
}
