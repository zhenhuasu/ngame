// Package service 实现 player 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/player/model"
	"ngame/internal/player/repo"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
)

// Service 实现 player.v1.Player 服务。
//
// 金币权威数据在 wallet 账本，player 表只保留经验/钻石等资料字段；
// GetProfile 会把 wallet 余额叠加到返回值，资料本身通过本地 + Redis 两级缓存降低读压力。
type Service struct {
	playerv1.UnimplementedPlayerServer

	repo   *repo.Repository
	wallet walletv1.WalletClient
	logger *zap.Logger

	profileCache *cache.Loader
}

// New 构造 player 服务。
// rdb 可为 nil（仅本地缓存）；walletCli 可为 nil（单测/降级时回退到 player 表金币）。
func New(r *repo.Repository, rdb redis.UniversalClient, walletCli walletv1.WalletClient, cacheCfg config.CacheConfig, logger *zap.Logger) *Service {
	profileTTL := time.Duration(cacheCfg.ProfileTTLSeconds) * time.Second
	if profileTTL <= 0 {
		profileTTL = 2 * time.Second
	}
	localTTL := time.Duration(cacheCfg.LocalTTLSeconds) * time.Second
	if localTTL <= 0 {
		localTTL = time.Second
	}
	local := cache.NewLocal(50000, localTTL)
	return &Service{
		repo:         r,
		wallet:       walletCli,
		logger:       logger,
		profileCache: cache.NewLoader(local, rdb, "player:profile:", profileTTL),
	}
}

// GetProfile 查询玩家资料，不存在则懒创建默认资料。
func (s *Service) GetProfile(ctx context.Context, req *playerv1.GetProfileRequest) (*playerv1.PlayerProfile, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	var p *model.Player
	found, err := s.profileCache.GetOrLoadJSON(ctx, strconv.FormatInt(playerID, 10), &p,
		func(ctx context.Context) (any, bool, error) {
			player, err := s.ensurePlayer(ctx, playerID)
			if err != nil {
				return nil, false, err
			}
			return player, true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, "query player failed")
	}
	if !found || p == nil {
		return nil, status.Error(codes.Internal, "query player failed")
	}

	// 金币展示以 wallet 账本为准；允许秒级最终一致，失败时回退到 player 表旧值，
	// 避免 wallet 短暂不可用导致资料接口整体不可用。
	if s.wallet != nil {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		balance, err := s.wallet.GetBalance(callCtx, &walletv1.GetBalanceRequest{PlayerId: playerID})
		cancel()
		if err == nil {
			p.Gold = balance.GetBalance()
		} else {
			s.logger.Debug("query wallet balance failed, fallback to player table",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
	}
	return toProfile(p), nil
}

// AddReward 发放奖励并返回最新资料。
//
// 金币通过 wallet 账本入账（biz_id 幂等），钻石/经验通过 reward_ledger 幂等；
// 两者使用同一 bizID 时，重复调用不会重复发放。
func (s *Service) AddReward(ctx context.Context, req *playerv1.AddRewardRequest) (*playerv1.PlayerProfile, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, status.Error(codes.Internal, "ensure player failed")
	}

	bizID := req.GetBizId()
	gold := req.GetGold()
	if gold != 0 && s.wallet != nil {
		if bizID == "" {
			// 无业务幂等键的直发奖励生成一次性流水号，避免阻塞正常发奖
			bizID = fmt.Sprintf("player_reward:%d:%d", playerID, time.Now().UnixNano())
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
			PlayerId: playerID,
			Amount:   gold,
			BizType:  "player_reward",
			BizId:    bizID,
		})
		cancel()
		if err != nil {
			s.logger.Error("credit wallet", zap.Int64("player_id", playerID), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "credit gold failed")
		}
		// 金币已由 wallet 记账，player 表不再重复累加
		gold = 0
	}
	if _, err := s.repo.AddRewardIdempotent(ctx, playerID, gold, req.GetDiamond(), req.GetExp(), bizID); err != nil {
		return nil, status.Error(codes.Internal, "add reward failed")
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	return s.GetProfile(ctx, &playerv1.GetProfileRequest{PlayerId: playerID})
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
//
// 金币走 wallet 账本（biz_type=battle_reward, biz_id=battleID），
// 经验走 reward_ledger（biz_id=battleID:exp）；两者均幂等，
// 即使 NATS 重复投递也不会重复发奖。
func (s *Service) HandleSettled(ctx context.Context, evt event.BattleSettled) error {
	if evt.PlayerID <= 0 || evt.BattleID == "" {
		return fmt.Errorf("invalid battle settled event")
	}
	if _, err := s.ensurePlayer(ctx, evt.PlayerID); err != nil {
		return err
	}
	if evt.Gold > 0 {
		if s.wallet != nil {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: evt.PlayerID,
				Amount:   evt.Gold,
				BizType:  "battle_reward",
				BizId:    evt.BattleID,
			})
			cancel()
			if err != nil {
				return err
			}
		} else if _, err := s.repo.AddRewardIdempotent(ctx, evt.PlayerID, evt.Gold, 0, 0, "battle:"+evt.BattleID); err != nil {
			return err
		}
	}
	if evt.Exp > 0 {
		bizID := "battle:" + evt.BattleID + ":exp"
		if s.wallet == nil {
			// 无 wallet 时金币与经验共用同一流水，避免重复插入
			bizID = "battle:" + evt.BattleID
		}
		if _, err := s.repo.AddRewardIdempotent(ctx, evt.PlayerID, 0, 0, evt.Exp, bizID); err != nil {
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
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(evt.PlayerID, 10))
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
