// Package service 实现 player 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/player/model"
	"ngame/internal/player/repo"
	"ngame/pkg/event"
)

// Service 实现 player.v1.Player 服务。
type Service struct {
	playerv1.UnimplementedPlayerServer

	repo   *repo.Repository
	logger *zap.Logger
}

// New 构造 player 服务。
func New(r *repo.Repository, logger *zap.Logger) *Service {
	return &Service{repo: r, logger: logger}
}

// GetProfile 查询玩家资料，不存在则懒创建默认资料。
func (s *Service) GetProfile(ctx context.Context, req *playerv1.GetProfileRequest) (*playerv1.PlayerProfile, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	p, err := s.ensurePlayer(ctx, req.GetPlayerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query player failed")
	}
	return toProfile(p), nil
}

// AddReward 发放奖励并返回最新资料。
func (s *Service) AddReward(ctx context.Context, req *playerv1.AddRewardRequest) (*playerv1.PlayerProfile, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	if _, err := s.ensurePlayer(ctx, req.GetPlayerId()); err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}
	if err := s.repo.AddReward(ctx, req.GetPlayerId(), req.GetGold(), req.GetDiamond(), req.GetExp()); err != nil {
		return nil, status.Error(codes.Internal, "add reward failed")
	}
	p, err := s.repo.GetPlayer(ctx, req.GetPlayerId())
	if err != nil || p == nil {
		return nil, status.Error(codes.Internal, "reload player failed")
	}
	return toProfile(p), nil
}

// UpdateProgress 更新关卡进度：只在新成绩更优时覆盖。
func (s *Service) UpdateProgress(ctx context.Context, req *playerv1.UpdateProgressRequest) (*playerv1.UpdateProgressReply, error) {
	if req.GetPlayerId() <= 0 || req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and stage_id required")
	}
	cur, err := s.repo.GetProgress(ctx, req.GetPlayerId(), req.GetStageId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query progress failed")
	}
	now := time.Now()
	if cur == nil {
		cur = &model.StageProgress{
			PlayerID:  req.GetPlayerId(),
			StageID:   req.GetStageId(),
			Stars:     req.GetStars(),
			BestTicks: req.GetTicks(),
			UpdatedAt: now,
		}
		if err := s.repo.CreateProgress(ctx, cur); err != nil {
			return nil, status.Error(codes.Internal, "create progress failed")
		}
		return &playerv1.UpdateProgressReply{Ok: true}, nil
	}
	// 更优判定：星级更高，或星级相同但用时更短（0 视为未通关）
	better := req.GetStars() > cur.Stars ||
		(req.GetStars() == cur.Stars && (cur.BestTicks == 0 || req.GetTicks() < cur.BestTicks))
	if better {
		cur.Stars = req.GetStars()
		cur.BestTicks = req.GetTicks()
		cur.UpdatedAt = now
		if err := s.repo.UpdateProgress(ctx, cur); err != nil {
			return nil, status.Error(codes.Internal, "update progress failed")
		}
	}
	return &playerv1.UpdateProgressReply{Ok: true}, nil
}

// HandleSettled 消费战斗结算事件：发放奖励并更新进度。
// 幂等由调用方（NATS 消费者）按 battle_id 去重保证。
func (s *Service) HandleSettled(ctx context.Context, evt event.BattleSettled) error {
	if evt.PlayerID <= 0 || evt.BattleID == "" {
		return fmt.Errorf("invalid battle settled event")
	}
	if _, err := s.ensurePlayer(ctx, evt.PlayerID); err != nil {
		return err
	}
	if evt.Gold > 0 || evt.Exp > 0 {
		if err := s.repo.AddReward(ctx, evt.PlayerID, evt.Gold, 0, evt.Exp); err != nil {
			return err
		}
	}
	if evt.StageID > 0 {
		if _, err := s.UpdateProgress(ctx, &playerv1.UpdateProgressRequest{
			PlayerId: evt.PlayerID,
			StageId:  evt.StageID,
			Stars:    evt.Stars,
			Ticks:    evt.Ticks,
		}); err != nil {
			return err
		}
	}
	s.logger.Info("battle settled handled",
		zap.String("battle_id", evt.BattleID),
		zap.Int64("player_id", evt.PlayerID),
		zap.Int32("stars", evt.Stars),
	)
	return nil
}

// ensurePlayer 保证玩家资料存在，不存在则懒创建。
func (s *Service) ensurePlayer(ctx context.Context, playerID int64) (*model.Player, error) {
	p, err := s.repo.GetPlayer(ctx, playerID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	p = &model.Player{
		ID:        playerID,
		AccountID: playerID,
		Nickname:  fmt.Sprintf("player_%d", playerID),
		Level:     1,
	}
	if err := s.repo.CreatePlayer(ctx, p); err != nil {
		// 并发懒创建可能冲突，回查一次
		if p2, err2 := s.repo.GetPlayer(ctx, playerID); err2 == nil && p2 != nil {
			return p2, nil
		}
		return nil, err
	}
	return p, nil
}

func toProfile(p *model.Player) *playerv1.PlayerProfile {
	level := p.Level
	if level <= 0 {
		level = int32(1 + p.Exp/100)
	}
	return &playerv1.PlayerProfile{
		PlayerId: p.ID,
		Nickname: p.Nickname,
		Level:    level,
		Exp:      p.Exp,
		Gold:     p.Gold,
		Diamond:  p.Diamond,
	}
}
