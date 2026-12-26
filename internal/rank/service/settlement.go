package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/rank/model"
	"ngame/internal/rank/store"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// errSettlementLocked 表示其他实例正在结算同一赛季，本轮跳过等待下次重试。
var errSettlementLocked = errors.New("season settlement lock held")

// errSeasonDisabled 表示赛季已被运营下架，不应继续自动或手动结算。
var errSeasonDisabled = errors.New("season disabled")

// RunSettlement 启动后台结算循环，直到 ctx 取消。
//
// 每轮先按配置周期刷新赛季配置（使管理端在其他副本创建的赛季可见），
// 再扫描到期赛季并用分布式锁选主结算；每个赛季结算失败只记日志/指标，
// 下轮继续重试，已完成或部分完成的阶段通过幂等表与唯一键跳过。
func (s *Service) RunSettlement(ctx context.Context) {
	interval := time.Duration(s.cfg.SettlementIntervalSeconds) * time.Second
	refreshEvery := time.Duration(s.cfg.ConfigRefreshSeconds) * time.Second
	s.logger.Info("rank settlement task started",
		zap.Duration("interval", interval),
		zap.Duration("config_refresh", refreshEvery))

	lastRefresh := time.Time{}
	s.refreshSeasonsIfDue(ctx, &lastRefresh, refreshEvery)
	s.settleDueSeasons(ctx, s.now())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshSeasonsIfDue(ctx, &lastRefresh, refreshEvery)
			s.settleDueSeasons(ctx, s.now())
		}
	}
}

// refreshSeasonsIfDue 到达刷新周期时从 MySQL 重载赛季配置缓存。
func (s *Service) refreshSeasonsIfDue(ctx context.Context, last *time.Time, every time.Duration) {
	if !last.IsZero() && time.Since(*last) < every {
		return
	}
	if err := s.LoadSeasons(ctx); err != nil {
		s.logger.Warn("refresh rank seasons failed", zap.Error(err))
		return
	}
	*last = time.Now()
}

// settleDueSeasons 扫描所有已到结束时间的活动赛季并尝试结算。
func (s *Service) settleDueSeasons(ctx context.Context, now time.Time) {
	if s.repo == nil {
		return
	}
	due, err := s.repo.ListDueSeasons(ctx, now.Unix())
	if err != nil {
		s.logger.Error("list due rank seasons", zap.Error(err))
		return
	}
	for i := range due {
		seasonID := due[i].SeasonID
		settleCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.SettlementLockTTLSeconds)*time.Second)
		rewarded, rows, already, err := s.settleWithLock(settleCtx, seasonID)
		cancel()
		// 锁被其他实例持有，或赛季在扫描后被下架：本轮跳过，不算结算失败。
		if errors.Is(err, errSettlementLocked) || errors.Is(err, errSeasonDisabled) {
			continue
		}
		if err != nil {
			metrics.RankSettlementTotal.WithLabelValues("failed").Inc()
			s.logger.Error("settle rank season failed",
				zap.Int64("season_id", seasonID), zap.Error(err))
			continue
		}
		if already {
			continue
		}
		metrics.RankSettlementTotal.WithLabelValues("ok").Inc()
		s.logger.Info("rank season settled",
			zap.Int64("season_id", seasonID),
			zap.Int("rewarded", rewarded),
			zap.Int("snapshot_rows", rows))
	}
}

// SettleSeason 手动触发已结束赛季结算，与后台任务共用同一加锁与幂等流程。
func (s *Service) SettleSeason(ctx context.Context, req *rankv1.SettleSeasonRequest) (*rankv1.SettleSeasonReply, error) {
	if req.GetSeasonId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "season_id required")
	}
	season, err := s.getSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query season failed")
	}
	if season == nil {
		return nil, status.Error(codes.NotFound, "season not found")
	}
	if season.Status == model.SeasonStatusSettled {
		return &rankv1.SettleSeasonReply{Ok: true, Reason: "already settled"}, nil
	}
	if season.Status == model.SeasonStatusDisabled {
		return nil, status.Error(codes.FailedPrecondition, "season disabled")
	}
	now := s.now()
	if season.EndAt <= 0 || now.Unix() < season.EndAt {
		return nil, status.Error(codes.FailedPrecondition, "season not ended")
	}
	rewarded, rows, already, err := s.settleWithLock(ctx, season.SeasonID)
	if errors.Is(err, errSettlementLocked) {
		return nil, status.Error(codes.Aborted, "season settlement in progress")
	}
	if errors.Is(err, errSeasonDisabled) {
		return nil, status.Error(codes.FailedPrecondition, "season disabled")
	}
	if err != nil {
		metrics.RankSettlementTotal.WithLabelValues("failed").Inc()
		s.logger.Error("manual settle rank season failed",
			zap.Int64("season_id", season.SeasonID), zap.Error(err))
		return nil, status.Error(codes.Internal, "settle season failed")
	}
	metrics.RankSettlementTotal.WithLabelValues("ok").Inc()
	reply := &rankv1.SettleSeasonReply{
		Ok:           true,
		Rewarded:     int32(rewarded),
		SnapshotRows: int32(rows),
	}
	if already {
		reply.Reason = "already settled"
	}
	return reply, nil
}

// settleWithLock 获取赛季结算分布式锁后执行实际结算；锁不可用（单测 rdb=nil）时直接执行。
func (s *Service) settleWithLock(ctx context.Context, seasonID int64) (rewarded, rows int, already bool, err error) {
	if s.rdb != nil {
		key := fmt.Sprintf("rank:season:%d:settle", seasonID)
		release, ok, lerr := lock.Acquire(ctx, s.rdb, key, time.Duration(s.cfg.SettlementLockTTLSeconds)*time.Second)
		if lerr != nil {
			return 0, 0, false, fmt.Errorf("acquire settlement lock: %w", lerr)
		}
		if !ok {
			return 0, 0, false, errSettlementLocked
		}
		defer release()
	}
	// 锁内重新读取赛季，防止拿到锁后发现其他副本已经完成结算。
	season, err := s.repo.GetSeason(ctx, seasonID)
	if err != nil {
		return 0, 0, false, err
	}
	if season == nil {
		return 0, 0, false, fmt.Errorf("season not found: %d", seasonID)
	}
	if season.Status == model.SeasonStatusSettled {
		return 0, 0, true, nil
	}
	if season.Status != model.SeasonStatusActive {
		return 0, 0, false, errSeasonDisabled
	}
	rewarded, rows, err = s.settleSeasonLocked(ctx, season)
	return rewarded, rows, false, err
}

// settleSeasonLocked 在已持有锁的前提下完成：榜单快照落库 → 前 N 名幂等发奖 → 标记赛季结算。
//
// 任何一步失败都直接返回错误且不推进赛季状态；重试时快照与发奖记录通过唯一键跳过，
// 已完成发放的玩家不会重复入账，未完成的继续补齐。
func (s *Service) settleSeasonLocked(ctx context.Context, season *model.Season) (int, int, error) {
	boards, err := s.backend.Boards(ctx, season.SeasonID)
	if err != nil {
		return 0, 0, fmt.Errorf("load season boards: %w", err)
	}
	boardSet := make(map[string]struct{}, len(boards)+1)
	for _, b := range boards {
		if b != "" {
			boardSet[b] = struct{}{}
		}
	}
	// 总星级榜即使没有写入也纳入结算集合，保证结算后可以查询到空快照结果。
	boardSet[model.BoardTotalStars] = struct{}{}
	boardIDs := make([]string, 0, len(boardSet))
	for b := range boardSet {
		boardIDs = append(boardIDs, b)
	}
	sort.Strings(boardIDs)

	rules, err := model.ParseRewardRules(season.RewardRulesJSON)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid season reward rules: %w", err)
	}
	topN := season.TopN
	if topN <= 0 {
		topN = 100
	}
	now := s.now()
	snapshotRows := 0
	var totalEntries []store.Entry
	for _, boardID := range boardIDs {
		board, boardKey, redisKey, ok := resolveBoard(season.SeasonID, boardID)
		if !ok {
			s.logger.Warn("skip unknown rank board",
				zap.Int64("season_id", season.SeasonID), zap.String("board", boardID))
			continue
		}
		entries, err := s.backend.Top(ctx, redisKey, int(topN))
		if err != nil {
			return 0, 0, fmt.Errorf("read board %s: %w", boardID, err)
		}
		if board == model.BoardTotalStars && boardKey == "" {
			totalEntries = entries
		}
		if len(entries) == 0 {
			continue
		}
		rows := make([]model.SeasonSnapshot, 0, len(entries))
		for i, e := range entries {
			rows = append(rows, model.SeasonSnapshot{
				SeasonID:  season.SeasonID,
				Board:     board,
				BoardKey:  boardKey,
				Rank:      int32(i + 1),
				PlayerID:  e.PlayerID,
				Score:     e.Score,
				CreatedAt: now,
			})
		}
		inserted, err := s.repo.InsertSnapshots(ctx, rows)
		if err != nil {
			return 0, 0, fmt.Errorf("save snapshot board %s: %w", boardID, err)
		}
		snapshotRows += inserted
	}

	rewarded := 0
	for i, e := range totalEntries {
		rank := int32(i + 1)
		rw := model.RewardForRank(rules, rank)
		rewardJSON := "{}"
		if rw != nil {
			if b, merr := json.Marshal(rw); merr == nil {
				rewardJSON = string(b)
			}
		}
		bizID := fmt.Sprintf("rank_season:%d:%d", season.SeasonID, e.PlayerID)
		existing, err := s.repo.GetSeasonReward(ctx, season.SeasonID, e.PlayerID)
		if err != nil {
			return 0, 0, fmt.Errorf("query season reward: %w", err)
		}
		if existing == nil {
			row := &model.SeasonReward{
				SeasonID:   season.SeasonID,
				PlayerID:   e.PlayerID,
				Rank:       rank,
				BizID:      bizID,
				RewardJSON: rewardJSON,
				Status:     model.RewardStatusPending,
				CreatedAt:  now,
				UpdatedAt:  now,
			}
			inserted, err := s.repo.CreateSeasonRewardIfAbsent(ctx, row)
			if err != nil {
				return 0, 0, fmt.Errorf("create season reward: %w", err)
			}
			if inserted {
				existing = row
			} else {
				existing, err = s.repo.GetSeasonReward(ctx, season.SeasonID, e.PlayerID)
				if err != nil {
					return 0, 0, fmt.Errorf("reload season reward: %w", err)
				}
				if existing == nil {
					return 0, 0, fmt.Errorf("season reward disappeared for player %d", e.PlayerID)
				}
			}
		}
		if existing.Status == model.RewardStatusCompleted {
			continue
		}
		if rw == nil || rw.IsEmpty() {
			if err := s.repo.CompleteSeasonReward(ctx, season.SeasonID, e.PlayerID); err != nil {
				return 0, 0, err
			}
			rewarded++
			continue
		}
		if err := s.grantSeasonReward(ctx, e.PlayerID, bizID, rw); err != nil {
			s.logger.Error("grant season reward failed",
				zap.Int64("season_id", season.SeasonID),
				zap.Int64("player_id", e.PlayerID),
				zap.String("biz_id", bizID),
				zap.Error(err))
			_ = s.repo.FailSeasonReward(ctx, season.SeasonID, e.PlayerID, err.Error())
			return 0, 0, fmt.Errorf("grant season reward: %w", err)
		}
		if err := s.repo.CompleteSeasonReward(ctx, season.SeasonID, e.PlayerID); err != nil {
			return 0, 0, err
		}
		rewarded++
	}

	settledAt := s.now()
	if err := s.repo.MarkSeasonSettled(ctx, season.SeasonID, settledAt.Unix()); err != nil {
		return 0, 0, fmt.Errorf("mark season settled: %w", err)
	}
	s.mu.Lock()
	if cached := s.seasons[season.SeasonID]; cached != nil {
		cp := *cached
		cp.Status = model.SeasonStatusSettled
		cp.SettledAt = settledAt.Unix()
		cp.UpdatedAt = settledAt
		s.seasons[season.SeasonID] = &cp
	}
	s.mu.Unlock()
	return rewarded, snapshotRows, nil
}

// resolveBoard 把赛季榜单标识（total_stars / stage:<id> / mode:<mode>）解析为快照字段与 Redis key。
func resolveBoard(seasonID int64, boardID string) (board, boardKey, redisKey string, ok bool) {
	switch {
	case boardID == model.BoardTotalStars:
		return model.BoardTotalStars, "", store.SeasonTotalStarsKey(seasonID), true
	case strings.HasPrefix(boardID, "stage:"):
		raw := strings.TrimPrefix(boardID, "stage:")
		var stageID int64
		if _, err := fmt.Sscanf(raw, "%d", &stageID); err != nil || stageID <= 0 {
			return "", "", "", false
		}
		return model.BoardStage, fmt.Sprintf("%d", stageID), store.SeasonStageKey(seasonID, int32(stageID)), true
	case strings.HasPrefix(boardID, "mode:"):
		mode := normalizeMode(strings.TrimPrefix(boardID, "mode:"))
		if mode == "" {
			return "", "", "", false
		}
		return model.BoardMode, mode, store.SeasonModeKey(seasonID, mode), true
	default:
		return "", "", "", false
	}
}

// grantSeasonReward 按统一 biz_id 幂等发放赛季奖励：
// 金币/钻石走 wallet 账本（biz_type=rank_season_reward），经验走 reward_ledger，
// 道具走 inventory 流水；任一步失败由结算重试补齐且不会重复发放。
func (s *Service) grantSeasonReward(ctx context.Context, playerID int64, bizID string, rw *reward.Reward) error {
	if rw == nil || rw.IsEmpty() {
		return nil
	}
	if s.wallet != nil {
		if rw.Gold > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Gold, BizType: "rank_season_reward", BizId: bizID, Currency: "gold",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit gold: %w", err)
			}
		}
		if rw.Diamond > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Diamond, BizType: "rank_season_reward", BizId: bizID, Currency: "diamond",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit diamond: %w", err)
			}
		}
	} else {
		if rw.Gold > 0 {
			if s.player == nil {
				return fmt.Errorf("player client unavailable")
			}
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
				PlayerId: playerID, Gold: rw.Gold, BizId: bizID + ":gold",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("grant gold: %w", err)
			}
		}
		if rw.Diamond > 0 {
			if s.player == nil {
				return fmt.Errorf("player client unavailable")
			}
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
				PlayerId: playerID, Diamond: rw.Diamond, BizId: bizID + ":diamond",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("grant diamond: %w", err)
			}
		}
	}
	if rw.Exp > 0 {
		if s.player == nil {
			return fmt.Errorf("player client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: playerID, Exp: rw.Exp, BizId: bizID + ":exp",
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant exp: %w", err)
		}
	}
	for _, it := range rw.Items {
		if s.inventory == nil {
			return fmt.Errorf("inventory client unavailable")
		}
		itemBizID := fmt.Sprintf("%s:item:%d", bizID, it.ItemID)
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: playerID, ItemId: it.ItemID, Count: it.Count, BizId: itemBizID,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	return nil
}
