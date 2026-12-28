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
// 这样上游无论是超时重试还是消息重投，都不会造成金币/钻石重复入账。
// currency 为空时默认金币，保持旧客户端兼容。
type Service struct {
	walletv1.UnimplementedWalletServer

	repo   *repo.Repository
	logger *zap.Logger
}

// New 构造 wallet 服务。
func New(r *repo.Repository, logger *zap.Logger) *Service {
	return &Service{repo: r, logger: logger}
}

// Credit 增加金币或钻石。
func (s *Service) Credit(ctx context.Context, req *walletv1.CreditRequest) (*walletv1.BalanceReply, error) {
	currency, err := normalizeCurrency(req.GetCurrency())
	if err != nil {
		return nil, err
	}
	if err := validate(req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId()); err != nil {
		return nil, err
	}
	balance, duplicate, err := s.repo.Credit(ctx, req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId(), currency)
	if err != nil {
		s.logger.Error("credit wallet",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("currency", currency),
			zap.String("biz_type", req.GetBizType()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "credit failed")
	}
	return &walletv1.BalanceReply{
		PlayerId:  req.GetPlayerId(),
		Balance:   balance,
		Duplicate: duplicate,
		Currency:  currency,
	}, nil
}

// Debit 扣减金币或钻石，余额不足返回 FailedPrecondition。
func (s *Service) Debit(ctx context.Context, req *walletv1.DebitRequest) (*walletv1.BalanceReply, error) {
	currency, err := normalizeCurrency(req.GetCurrency())
	if err != nil {
		return nil, err
	}
	if err := validate(req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId()); err != nil {
		return nil, err
	}
	balance, duplicate, err := s.repo.Debit(ctx, req.GetPlayerId(), req.GetAmount(), req.GetBizType(), req.GetBizId(), currency)
	if errors.Is(err, repo.ErrInsufficient) {
		return nil, status.Errorf(codes.FailedPrecondition, "insufficient %s balance", currency)
	}
	if err != nil {
		s.logger.Error("debit wallet",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("currency", currency),
			zap.String("biz_type", req.GetBizType()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "debit failed")
	}
	return &walletv1.BalanceReply{
		PlayerId:  req.GetPlayerId(),
		Balance:   balance,
		Duplicate: duplicate,
		Currency:  currency,
	}, nil
}

// Refund 依据原始流水执行整单反向退款，并返回退款后的余额。
func (s *Service) Refund(ctx context.Context, req *walletv1.RefundRequest) (*walletv1.RefundReply, error) {
	currency, err := normalizeCurrency(req.GetCurrency())
	if err != nil {
		return nil, err
	}
	if req.GetPlayerId() <= 0 || req.GetAmount() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and amount must be positive")
	}
	if strings.TrimSpace(req.GetOriginalBizType()) == "" || strings.TrimSpace(req.GetOriginalBizId()) == "" ||
		strings.TrimSpace(req.GetRefundBizId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "original biz and refund biz_id required")
	}
	if len(req.GetOriginalBizType()) > 32 || len(req.GetOriginalBizId()) > 128 || len(req.GetRefundBizId()) > 128 {
		return nil, status.Error(codes.InvalidArgument, "biz field too long")
	}
	balance, duplicate, err := s.repo.Refund(ctx, req.GetPlayerId(), req.GetOriginalBizType(),
		req.GetOriginalBizId(), req.GetRefundBizId(), req.GetAmount(), currency)
	switch {
	case errors.Is(err, repo.ErrInsufficient):
		return nil, status.Errorf(codes.FailedPrecondition, "insufficient %s balance", currency)
	case errors.Is(err, repo.ErrOriginalNotFound):
		return nil, status.Error(codes.FailedPrecondition, "original ledger not found")
	case errors.Is(err, repo.ErrRefundAmountMismatch):
		return nil, status.Error(codes.InvalidArgument, "refund amount must equal original amount")
	case err != nil:
		s.logger.Error("refund wallet",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("currency", currency),
			zap.String("original_biz_id", req.GetOriginalBizId()),
			zap.String("refund_biz_id", req.GetRefundBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "refund failed")
	}
	return &walletv1.RefundReply{
		PlayerId:  req.GetPlayerId(),
		Balance:   balance,
		Duplicate: duplicate,
		Currency:  currency,
		Amount:    req.GetAmount(),
	}, nil
}

// GetBalance 查询指定币种余额。
func (s *Service) GetBalance(ctx context.Context, req *walletv1.GetBalanceRequest) (*walletv1.BalanceReply, error) {
	currency, err := normalizeCurrency(req.GetCurrency())
	if err != nil {
		return nil, err
	}
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	balance, err := s.repo.GetBalance(ctx, req.GetPlayerId(), currency)
	if err != nil {
		return nil, status.Error(codes.Internal, "query balance failed")
	}
	return &walletv1.BalanceReply{PlayerId: req.GetPlayerId(), Balance: balance, Currency: currency}, nil
}

// normalizeCurrency 校验并归一化币种字段，未知币种返回 InvalidArgument。
func normalizeCurrency(currency string) (string, error) {
	c, err := repo.NormalizeCurrency(strings.ToLower(strings.TrimSpace(currency)))
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "unsupported currency: %s", currency)
	}
	return c, nil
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
	if len(bizType) > 32 || len(bizID) > 128 {
		return status.Error(codes.InvalidArgument, "biz keys too long")
	}
	return nil
}
