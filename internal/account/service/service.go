// Package service 实现 account 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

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
	"ngame/pkg/idgen"
)

// Service 实现 account.v1.Account 服务。
type Service struct {
	accountv1.UnimplementedAccountServer

	repo   *repo.Repository
	ids    *idgen.Snowflake
	jwtCfg config.JWTConfig
	region string
	mq     broker.Broker
	logger *zap.Logger
}

// New 构造 account 服务。region 会写入签发的 JWT，供网关/后端做多 Region 路由。
// mq 可为 nil（单测或未配置消息中间件时跳过登录事件发布）。
func New(r *repo.Repository, ids *idgen.Snowflake, jwtCfg config.JWTConfig, region string, mq broker.Broker, logger *zap.Logger) *Service {
	return &Service{repo: r, ids: ids, jwtCfg: jwtCfg, region: region, mq: mq, logger: logger}
}

// GuestLogin 游客登录：按设备号查找或创建账号，返回 JWT。
func (s *Service) GuestLogin(ctx context.Context, req *accountv1.GuestLoginRequest) (*accountv1.LoginReply, error) {
	deviceID := strings.TrimSpace(req.GetDeviceId())
	if deviceID == "" {
		return nil, status.Error(codes.InvalidArgument, "device_id required")
	}
	acc, err := s.repo.FindByDeviceID(ctx, deviceID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query account failed")
	}
	if acc == nil {
		acc = &model.Account{ID: s.ids.Next(), DeviceID: &deviceID}
		if err := s.repo.Create(ctx, acc); err != nil {
			// 并发下同设备可能同时创建，冲突后回查一次即可
			acc, err = s.repo.FindByDeviceID(ctx, deviceID)
			if err != nil || acc == nil {
				return nil, status.Error(codes.Internal, "create account failed")
			}
		}
	}
	if acc.Status != 0 {
		return nil, status.Error(codes.PermissionDenied, "account banned")
	}
	reply, err := s.loginReply(acc.ID)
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
		return nil, status.Error(codes.Internal, "query account failed")
	}
	if existing != nil {
		return nil, status.Error(codes.AlreadyExists, "username taken")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.GetPassword()), bcrypt.DefaultCost)
	if err != nil {
		return nil, status.Error(codes.Internal, "hash password failed")
	}
	u := username
	acc := &model.Account{
		ID:           s.ids.Next(),
		Username:     &u,
		PasswordHash: string(hash),
	}
	if err := s.repo.Create(ctx, acc); err != nil {
		return nil, status.Error(codes.Internal, "create account failed")
	}
	return &accountv1.RegisterReply{PlayerId: acc.ID}, nil
}

// Login 用户名密码登录。
func (s *Service) Login(ctx context.Context, req *accountv1.LoginRequest) (*accountv1.LoginReply, error) {
	username := strings.TrimSpace(req.GetUsername())
	acc, err := s.repo.FindByUsername(ctx, username)
	if err != nil {
		return nil, status.Error(codes.Internal, "query account failed")
	}
	// 用户不存在与密码错误返回同一提示，避免账号枚举
	if acc == nil || bcrypt.CompareHashAndPassword([]byte(acc.PasswordHash), []byte(req.GetPassword())) != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid username or password")
	}
	if acc.Status != 0 {
		return nil, status.Error(codes.PermissionDenied, "account banned")
	}
	reply, err := s.loginReply(acc.ID)
	if err != nil {
		return nil, err
	}
	s.publishLogin(ctx, acc.ID)
	return reply, nil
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

func (s *Service) loginReply(playerID int64) (*accountv1.LoginReply, error) {
	ttl := time.Duration(s.jwtCfg.ExpireHours) * time.Hour
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	token, err := auth.SignWithRegion(s.jwtCfg.Secret, playerID, s.region, ttl)
	if err != nil {
		return nil, status.Error(codes.Internal, "sign token failed")
	}
	return &accountv1.LoginReply{Token: token, PlayerId: playerID}, nil
}
