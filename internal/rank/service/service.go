// Package service 实现 rank 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/pkg/event"
)

// Service 实现 rank.v1.Rank 服务。
//
// 排行榜使用 Redis ZSet 存储，score 越高排名越靠前。
// 结算事件驱动的更新是幂等的：同一玩家只保留更高分。
type Service struct {
	rankv1.UnimplementedRankServer

	rdb    redis.UniversalClient
	logger *zap.Logger
}

// New 构造 rank 服务。
func New(rdb redis.UniversalClient, logger *zap.Logger) *Service {
	return &Service{rdb: rdb, logger: logger}
}

// UpdateScore 更新玩家在指定关卡的分数（只增不减）。
func (s *Service) UpdateScore(ctx context.Context, req *rankv1.UpdateScoreRequest) (*rankv1.UpdateScoreReply, error) {
	if req.GetStageId() <= 0 || req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id and player_id required")
	}
	if err := s.upsert(ctx, req.GetStageId(), req.GetPlayerId(), req.GetScore()); err != nil {
		return nil, status.Error(codes.Internal, "update score failed")
	}
	return &rankv1.UpdateScoreReply{Ok: true}, nil
}

// GetTop 返回指定关卡的前 N 名。
func (s *Service) GetTop(ctx context.Context, req *rankv1.GetTopRequest) (*rankv1.GetTopReply, error) {
	if req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id required")
	}
	limit := req.GetLimit()
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	key := rankKey(req.GetStageId())
	zs, err := s.rdb.ZRevRangeWithScores(ctx, key, 0, int64(limit-1)).Result()
	if err != nil {
		return nil, status.Error(codes.Internal, "query rank failed")
	}
	entries := make([]*rankv1.RankEntry, 0, len(zs))
	for _, z := range zs {
		pid, err := strconv.ParseInt(fmt.Sprint(z.Member), 10, 64)
		if err != nil {
			continue
		}
		entries = append(entries, &rankv1.RankEntry{
			PlayerId: pid,
			Score:    int32(z.Score),
		})
	}
	return &rankv1.GetTopReply{Entries: entries}, nil
}

// HandleSettled 消费战斗结算事件，更新关卡排行榜。
// 分数规则：星级越高越靠前，同星级用时越短越靠前。
func (s *Service) HandleSettled(ctx context.Context, evt event.BattleSettled) error {
	if evt.StageID <= 0 || evt.PlayerID <= 0 || evt.Stars <= 0 {
		return nil
	}
	score := evt.Stars*1_000_000 - evt.Ticks
	if err := s.upsert(ctx, evt.StageID, evt.PlayerID, score); err != nil {
		return err
	}
	s.logger.Info("rank updated",
		zap.Int32("stage_id", evt.StageID),
		zap.Int64("player_id", evt.PlayerID),
		zap.Int32("score", score),
	)
	return nil
}

// upsert 仅在分数更高时写入，避免异步事件重投或旧成绩覆盖新纪录。
func (s *Service) upsert(ctx context.Context, stageID int32, playerID int64, score int32) error {
	key := rankKey(stageID)
	member := strconv.FormatInt(playerID, 10)
	cur, err := s.rdb.ZScore(ctx, key, member).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	if err == nil && cur >= float64(score) {
		return nil
	}
	return s.rdb.ZAdd(ctx, key, redis.Z{Score: float64(score), Member: member}).Err()
}

func rankKey(stageID int32) string {
	return fmt.Sprintf("rank:stage:%d", stageID)
}
