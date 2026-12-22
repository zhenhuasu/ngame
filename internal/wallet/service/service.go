// Package service 实现 wallet 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"errors"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/wallet/repo"
)

// Service 实现 wallet.v1.Wallet 服务。
//
// 所有写操作都要求携带 (biz_type, biz_id) 幂等键，
// 这样上游无论是超时重试还是消息重投，都不会造成金币重复入账。
type Service struct {
	walletv1.UnimplementedWalletServer

	repo   *repo.Repository
	logger *zap.Logger
}

// New 构造 wallet 服务。
func New(r *repo.Repository, logger *zap.Logger) *Service {
	return &Service{repo: r, logger: logger}
}

// Credit 增加金币。
func (s *Service) Credit(ctx context.Context, req *walletv1.CreditRequest) (*walletv1.BalanceReply, error) {
	if err := validate(req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId()); err != nil {
		return nil, err
	}
	balance, duplicate, err := s.repo.Credit(ctx, req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId())
	if err != nil {
		s.logger.Error("credit gold",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("biz_type", req.GetBizType()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "credit gold failed")
	}
	return &walletv1.BalanceReply{
		PlayerId:  req.GetPlayerId(),
		Balance:   balance,
		Duplicate: duplicate,
	}, nil
}

// Debit 扣减金币，余额不足返回 FailedPrecondition。
func (s *Service) Debit(ctx context.Context, req *walletv1.DebitRequest) (*walletv1.BalanceReply, error) {
	if err := validate(req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId()); err != nil {
		return nil, err
	}
	balance, duplicate, err := s.repo.Debit(ctx, req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId())
	if errors.Is(err, repo.ErrInsufficient) {
		return nil, status.Error(codes.FailedPrecondition, "insufficient gold balance")
	}
	if err != nil {
		s.logger.Error("debit gold",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("biz_type", req.GetBizType()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "debit gold failed")
	}
	return &walletv1.BalanceReply{
		PlayerId:  req.GetPlayerId(),
		Balance:   balance,
		Duplicate: duplicate,
	}, nil
}

// GetBalance 查询余额。
func (s *Service) GetBalance(ctx context.Context, req *walletv1.GetBalanceRequest) (*walletv1.BalanceReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	balance, err := s.repo.GetBalance(ctx, req.GetPlayerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query balance failed")
	}
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: balance}, nil
}

// validate 校验写请求参数。
//
// biz_type/biz_id 强制非空：缺少幂等键时上游重试会直接造成重复入账，
// 属于比「请求失败」更严重的资金风险，因此宁可拒绝请求。
func validate(playerID, amount int64, bizType, bizID string) error {
	if playerID <= 0 {
		return status.Error(codes.InvalidArgument, "player_id required")
	}
	if amount <= 0 {
		return status.Error(codes.InvalidArgument, "amount must be positive")
	}
	if strings.TrimSpace(bizType) == "" || strings.TrimSpace(bizID) == "" {
		return status.Error(codes.InvalidArgument, "biz_type and biz_id required")
	}
	return nil
}
