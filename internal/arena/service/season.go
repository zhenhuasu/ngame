package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	arenav1 "ngame/api/gen/go/arena/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/arena/model"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// errArenaSettleLocked 表示其他实例正在结算同一赛季，本轮跳过等待下次重试。
var errArenaSettleLocked = errors.New("arena season settlement lock held")

// errArenaSeasonDisabled 表示赛季已被下架，不参与自动/手动结算。
var errArenaSeasonDisabled = errors.New("arena season disabled")

// AdminCreateSeason 管理端创建竞技场赛季；积分/次数/奖励规则在创建时固化并记录审计。
func (s *Service) AdminCreateSeason(ctx context.Context, req *arenav1.AdminCreateSeasonRequest) (*arenav1.ArenaSeason, error) {
	if err := s.authorizeAdmin(ctx, req.GetOperatorId(), req.GetOperator(), "ops:write"); err != nil {
		return nil, err
	}
	audit := func(seasonID int64, opErr error) {
		s.recordAdminAudit(ctx, "arena.season.create", "arena_season", seasonID,
			req.GetOperator(), req.GetOperatorId(), req.GetRequestId(), map[string]any{
				"name": req.GetName(), "stage_id": req.GetStageId(),
				"start_at": req.GetStartAt(), "end_at": req.GetEndAt(),
				"daily_challenges": req.GetDailyChallenges(), "win_points": req.GetWinPoints(),
				"lose_points": req.GetLosePoints(), "defense_win_points": req.GetDefenseWinPoints(),
				"defense_daily_cap": req.GetDefenseDailyCap(), "top_n": req.GetTopN(),
			}, opErr)
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" || len(name) > 128 {
		err := status.Error(codes.InvalidArgument, "name required and <= 128 bytes")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	if req.GetStartAt() <= 0 || req.GetEndAt() <= req.GetStartAt() {
		err := status.Error(codes.InvalidArgument, "valid start_at and end_at required")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	if req.GetStageId() <= 0 {
		err := status.Error(codes.InvalidArgument, "stage_id required")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	daily := req.GetDailyChallenges()
	if daily <= 0 {
		daily = s.cfg.DefaultDailyChallenges
	}
	winPts := req.GetWinPoints()
	if winPts == 0 {
		winPts = s.cfg.DefaultWinPoints
	}
	if winPts < 0 {
		err := status.Error(codes.InvalidArgument, "win_points must be non-negative")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	losePts := req.GetLosePoints()
	if losePts == 0 {
		losePts = s.cfg.DefaultLosePoints
	}
	if losePts > 0 {
		// 统一存储为负值，语义固定为“挑战失败扣分”，避免正负号混用。
		losePts = -losePts
	}
	defWin := req.GetDefenseWinPoints()
	if defWin == 0 {
		defWin = s.cfg.DefaultDefenseWinPoints
	}
	if defWin < 0 {
		err := status.Error(codes.InvalidArgument, "defense_win_points must be non-negative")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	defCap := req.GetDefenseDailyCap()
	if defCap == 0 {
		defCap = s.cfg.DefaultDefenseDailyCap
	}
	if defCap < 0 {
		err := status.Error(codes.InvalidArgument, "defense_daily_cap must be non-negative")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	topN := req.GetTopN()
	if topN == 0 {
		topN = 100
	}
	if topN < 0 {
		err := status.Error(codes.InvalidArgument, "top_n must be non-negative")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	if _, err := model.ParseRewardRules(req.GetRewardRulesJson()); err != nil {
		gerr := status.Error(codes.InvalidArgument, err.Error())
		audit(req.GetSeasonId(), gerr)
		return nil, gerr
	}
	seasonID := req.GetSeasonId()
	if seasonID <= 0 {
		seasonID = s.ids.Next()
	}
	if existing, err := s.repo.GetSeason(ctx, seasonID); err != nil {
		return nil, status.Error(codes.Internal, "query season failed")
	} else if existing != nil {
		gerr := status.Error(codes.AlreadyExists, "season already exists")
		audit(seasonID, gerr)
		return nil, gerr
	}
	now := s.now()
	row := &model.Season{
		SeasonID: seasonID, Name: name, StartAt: req.GetStartAt(), EndAt: req.GetEndAt(),
		Status: model.SeasonStatusActive, StageID: req.GetStageId(),
		DailyChallenges: daily, WinPoints: winPts, LosePoints: losePts,
		DefenseWinPoints: defWin, DefenseDailyCap: defCap,
		RewardRulesJSON: req.GetRewardRulesJson(), TopN: topN,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateSeason(ctx, row); err != nil {
		gerr := status.Error(codes.Internal, "create season failed")
		s.logger.Error("create arena season failed", zap.Error(err))
		audit(seasonID, gerr)
		return nil, gerr
	}
	audit(seasonID, nil)
	return seasonToProto(row), nil
}

// AdminUpdateSeasonStatus 管理端启用/下架赛季；已结算赛季禁止再修改状态。
func (s *Service) AdminUpdateSeasonStatus(ctx context.Context, req *arenav1.AdminUpdateSeasonStatusRequest) (*arenav1.ArenaSeason, error) {
	if err := s.authorizeAdmin(ctx, req.GetOperatorId(), req.GetOperator(), "ops:write"); err != nil {
		return nil, err
	}
	audit := func(seasonID int64, opErr error) {
		s.recordAdminAudit(ctx, "arena.season.status", "arena_season", seasonID,
			req.GetOperator(), req.GetOperatorId(), req.GetRequestId(),
			map[string]any{"status": req.GetStatus()}, opErr)
	}
	if req.GetSeasonId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "season_id required")
	}
	st := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	if st != model.SeasonStatusActive && st != model.SeasonStatusDisabled {
		err := status.Error(codes.InvalidArgument, "status must be active or disabled")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	season, err := s.repo.GetSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query season failed")
	}
	if season == nil {
		err := status.Error(codes.NotFound, "season not found")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	if season.Status == model.SeasonStatusSettled {
		err := status.Error(codes.FailedPrecondition, "season already settled")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	updated, err := s.repo.UpdateSeasonStatus(ctx, season.SeasonID, st, s.now())
	if err != nil {
		gerr := status.Error(codes.Internal, "update season status failed")
		audit(req.GetSeasonId(), gerr)
		return nil, gerr
	}
	if !updated {
		err := status.Error(codes.FailedPrecondition, "season status not updated")
		audit(req.GetSeasonId(), err)
		return nil, err
	}
	season.Status = st
	season.UpdatedAt = s.now()
	audit(season.SeasonID, nil)
	return seasonToProto(season), nil
}

// AdminListSeasons 管理端查询赛季列表；按 operator_id>0 二次校验 ops:read 权限。
func (s *Service) AdminListSeasons(ctx context.Context, req *arenav1.AdminListSeasonsRequest) (*arenav1.AdminListSeasonsReply, error) {
	if err := s.authorizeAdmin(ctx, req.GetOperatorId(), req.GetOperator(), "ops:read"); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSeasons(ctx, req.GetActiveOnly())
	if err != nil {
		return nil, status.Error(codes.Internal, "list seasons failed")
	}
	out := make([]*arenav1.ArenaSeason, 0, len(rows))
	for i := range rows {
		out = append(out, seasonToProto(&rows[i]))
	}
	return &arenav1.AdminListSeasonsReply{Seasons: out}, nil
}

// AdminSettleSeason 管理端手动结算已结束赛季，与后台任务共用加锁与幂等流程。
func (s *Service) AdminSettleSeason(ctx context.Context, req *arenav1.AdminSettleSeasonRequest) (*arenav1.AdminSettleSeasonReply, error) {
	if err := s.authorizeAdmin(ctx, req.GetOperatorId(), req.GetOperator(), "ops:write"); err != nil {
		return nil, err
	}
	audit := func(seasonID int64, reply *arenav1.AdminSettleSeasonReply, opErr error) {
		params := map[string]any{}
		if reply != nil {
			params["rewarded"] = reply.GetRewarded()
			params["snapshot_rows"] = reply.GetSnapshotRows()
			params["reason"] = reply.GetReason()
		}
		s.recordAdminAudit(ctx, "arena.season.settle", "arena_season", seasonID,
			req.GetOperator(), req.GetOperatorId(), req.GetRequestId(), params, opErr)
	}
	if req.GetSeasonId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "season_id required")
	}
	season, err := s.repo.GetSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query season failed")
	}
	if season == nil {
		gerr := status.Error(codes.NotFound, "season not found")
		audit(req.GetSeasonId(), nil, gerr)
		return nil, gerr
	}
	if season.Status == model.SeasonStatusSettled {
		reply := &arenav1.AdminSettleSeasonReply{Ok: true, Reason: "already settled"}
		audit(season.SeasonID, reply, nil)
		return reply, nil
	}
	if season.Status == model.SeasonStatusDisabled {
		gerr := status.Error(codes.FailedPrecondition, "season disabled")
		audit(season.SeasonID, nil, gerr)
		return nil, gerr
	}
	if season.EndAt <= 0 || s.now().Unix() < season.EndAt {
		gerr := status.Error(codes.FailedPrecondition, "season not ended")
		audit(season.SeasonID, nil, gerr)
		return nil, gerr
	}
	rewarded, rows, already, solveErr := s.settleWithLock(ctx, season.SeasonID)
	if errors.Is(solveErr, errArenaSettleLocked) {
		gerr := status.Error(codes.Aborted, "season settlement in progress")
		audit(season.SeasonID, nil, gerr)
		return nil, gerr
	}
	if errors.Is(solveErr, errArenaSeasonDisabled) {
		gerr := status.Error(codes.FailedPrecondition, "season disabled")
		audit(season.SeasonID, nil, gerr)
		return nil, gerr
	}
	if solveErr != nil {
		metrics.ArenaSeasonSettleTotal.WithLabelValues("failed").Inc()
		gerr := status.Error(codes.Internal, "settle season failed")
		audit(season.SeasonID, nil, solveErr)
		return nil, gerr
	}
	metrics.ArenaSeasonSettleTotal.WithLabelValues("ok").Inc()
	reply := &arenav1.AdminSettleSeasonReply{
		Ok: true, Rewarded: int32(rewarded), SnapshotRows: int32(rows),
	}
	if already {
		reply.Reason = "already settled"
	}
	audit(season.SeasonID, reply, nil)
	return reply, nil
}

// settleWithLock 获取赛季结算分布式锁后执行幂等结算；锁不可用（单测 rdb=nil）时直接执行。
func (s *Service) settleWithLock(ctx context.Context, seasonID int64) (rewarded, rows int, already bool, err error) {
	if s.rdb != nil {
		key := fmt.Sprintf("lock:arena:season_settle:%d", seasonID)
		release, ok, lerr := lock.Acquire(ctx, s.rdb, key, time.Duration(s.cfg.SettlementLockTTLSeconds)*time.Second)
		if lerr != nil {
			return 0, 0, false, fmt.Errorf("acquire arena settle lock: %w", lerr)
		}
		if !ok {
			return 0, 0, false, errArenaSettleLocked
		}
		defer release()
	}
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
		return 0, 0, false, errArenaSeasonDisabled
	}
	rewarded, rows, err = s.settleSeasonLocked(ctx, season)
	return rewarded, rows, false, err
}

// settleSeasonLocked 在持锁前提下完成：过期挑战收敛 → 榜单快照 → 前 N 名幂等发奖 → 标记已结算。
//
// 任一步失败不推进赛季状态；重试时快照与奖励占位通过唯一键跳过，已完成发放的玩家不会重复入账。
func (s *Service) settleSeasonLocked(ctx context.Context, season *model.Season) (int, int, error) {
	now := s.now()
	// 未完成挑战在新赛季不再是有效战斗结果，统一标记过期避免后续事件污染已结算赛季。
	if _, err := s.repo.ExpirePendingChallenges(ctx, season.SeasonID, now); err != nil {
		return 0, 0, fmt.Errorf("expire pending challenges: %w", err)
	}
	topN := season.TopN
	if topN <= 0 {
		topN = 100
	}
	ratings, err := s.repo.ListRatings(ctx, season.SeasonID, int(topN))
	if err != nil {
		return 0, 0, fmt.Errorf("list season ratings: %w", err)
	}
	// 落榜快照保存前 topN 名，作为历史榜查询依据；唯一键保证重试幂等。
	snapshots := make([]model.SeasonSnapshot, 0, len(ratings))
	for i := range ratings {
		r := &ratings[i]
		snapshots = append(snapshots, model.SeasonSnapshot{
			SeasonID: season.SeasonID, Rank: int32(i + 1),
			PlayerID: r.PlayerID, Rating: r.Rating, CreatedAt: now,
		})
	}
	rows, err := s.repo.InsertSnapshots(ctx, snapshots)
	if err != nil {
		return 0, 0, fmt.Errorf("insert snapshots: %w", err)
	}
	rules, err := model.ParseRewardRules(season.RewardRulesJSON)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid arena reward rules: %w", err)
	}
	rewarded := 0
	for i := range ratings {
		entry := &ratings[i]
		rank := int32(i + 1)
		rw := model.RewardForRank(rules, rank)
		rewardJSON := "{}"
		if !rw.IsEmpty() {
			if b, merr := json.Marshal(rw); merr == nil {
				rewardJSON = string(b)
			}
		}
		bizID := fmt.Sprintf("arena_season:%d:%d", season.SeasonID, entry.PlayerID)
		existing, gerr := s.repo.GetSeasonReward(ctx, season.SeasonID, entry.PlayerID)
		if gerr != nil {
			return 0, 0, fmt.Errorf("query season reward: %w", gerr)
		}
		if existing == nil {
			row := &model.SeasonReward{
				SeasonID: season.SeasonID, PlayerID: entry.PlayerID,
				Rank: rank, BizID: bizID, RewardJSON: rewardJSON,
				Status: model.RewardStatusPending, CreatedAt: now, UpdatedAt: now,
			}
			inserted, cerr := s.repo.CreateSeasonRewardIfAbsent(ctx, row)
			if cerr != nil {
				return 0, 0, fmt.Errorf("create season reward: %w", cerr)
			}
			if inserted {
				existing = row
			} else {
				existing, gerr = s.repo.GetSeasonReward(ctx, season.SeasonID, entry.PlayerID)
				if gerr != nil || existing == nil {
					return 0, 0, fmt.Errorf("reload season reward failed")
				}
			}
		}
		if existing.Status == model.RewardStatusCompleted {
			continue
		}
		if rw.IsEmpty() {
			if cerr := s.repo.CompleteSeasonReward(ctx, season.SeasonID, entry.PlayerID, now); cerr != nil {
				return 0, 0, cerr
			}
			rewarded++
			continue
		}
		if gerr := s.grantSeasonReward(ctx, entry.PlayerID, existing.BizID, rw); gerr != nil {
			metrics.ArenaSeasonRewardTotal.WithLabelValues("failed").Inc()
			s.logger.Error("grant arena season reward failed",
				zap.Int64("season_id", season.SeasonID),
				zap.Int64("player_id", entry.PlayerID),
				zap.String("biz_id", existing.BizID), zap.Error(gerr))
			_ = s.repo.FailSeasonReward(ctx, season.SeasonID, entry.PlayerID, gerr.Error(), now)
			return 0, 0, fmt.Errorf("grant arena season reward: %w", gerr)
		}
		metrics.ArenaSeasonRewardTotal.WithLabelValues("ok").Inc()
		if cerr := s.repo.CompleteSeasonReward(ctx, season.SeasonID, entry.PlayerID, now); cerr != nil {
			return 0, 0, cerr
		}
		rewarded++
	}
	if err := s.repo.MarkSeasonSettled(ctx, season.SeasonID, now.Unix(), now); err != nil {
		return 0, 0, fmt.Errorf("mark arena season settled: %w", err)
	}
	return rewarded, rows, nil
}

// grantSeasonReward 按稳定 biz_id 幂等发放赛季奖励：
// 金币/钻石走 wallet 账本，经验走 player.AddReward，道具走 inventory.AddItem。
func (s *Service) grantSeasonReward(ctx context.Context, playerID int64, bizID string, rw *reward.Reward) error {
	if rw == nil || rw.IsEmpty() {
		return nil
	}
	if rw.Gold > 0 || rw.Diamond > 0 {
		if s.wallet == nil {
			return errors.New("wallet client unavailable")
		}
		for _, cur := range []struct {
			currency string
			amount   int64
		}{{"gold", rw.Gold}, {"diamond", rw.Diamond}} {
			if cur.amount <= 0 {
				continue
			}
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: cur.amount, BizType: "arena_season_reward",
				BizId: bizID + ":" + cur.currency, Currency: cur.currency,
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit %s: %w", cur.currency, err)
			}
		}
	}
	if rw.Exp > 0 {
		if s.player == nil {
			return errors.New("player client unavailable")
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
			return errors.New("inventory client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: playerID, ItemId: it.ItemID, Count: it.Count,
			BizId: fmt.Sprintf("%s:item:%d", bizID, it.ItemID),
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	return nil
}

// RunSettlement 启动后台赛季结算与奖励重试循环，直到 ctx 取消。
// 多副本通过分布式锁选主，失败仅记日志/指标并在下轮重试，不影响在线挑战。
func (s *Service) RunSettlement(ctx context.Context) {
	interval := time.Duration(s.cfg.SettlementIntervalSeconds) * time.Second
	s.logger.Info("arena settlement task started", zap.Duration("interval", interval))
	s.settleDueOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.settleDueOnce(ctx)
		}
	}
}

// settleDueOnce 执行一轮到期赛季结算与未完成奖励重试。
func (s *Service) settleDueOnce(ctx context.Context) {
	if due, err := s.repo.ListDueSeasons(ctx, s.now().Unix()); err != nil {
		s.logger.Warn("list due arena seasons failed", zap.Error(err))
	} else {
		for i := range due {
			seasonID := due[i].SeasonID
			settleCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.SettlementLockTTLSeconds)*time.Second)
			rewarded, rows, already, serr := s.settleWithLock(settleCtx, seasonID)
			cancel()
			if errors.Is(serr, errArenaSettleLocked) || errors.Is(serr, errArenaSeasonDisabled) {
				continue
			}
			if serr != nil {
				metrics.ArenaSeasonSettleTotal.WithLabelValues("failed").Inc()
				s.logger.Error("settle arena season failed", zap.Int64("season_id", seasonID), zap.Error(serr))
				continue
			}
			if already {
				metrics.ArenaSeasonSettleTotal.WithLabelValues("duplicate").Inc()
				continue
			}
			metrics.ArenaSeasonSettleTotal.WithLabelValues("ok").Inc()
			s.logger.Info("arena season settled",
				zap.Int64("season_id", seasonID),
				zap.Int("rewarded", rewarded), zap.Int("snapshot_rows", rows))
		}
	}
	// 已结算赛季若仍有 pending/failed 奖励，按记录中的 biz_id 幂等补齐。
	pending, err := s.repo.ListPendingSeasonRewards(ctx, 0, 100)
	if err != nil {
		s.logger.Warn("list pending arena rewards failed", zap.Error(err))
		return
	}
	for i := range pending {
		row := &pending[i]
		rw, perr := reward.Parse(row.RewardJSON)
		if perr != nil {
			_ = s.repo.FailSeasonReward(ctx, row.SeasonID, row.PlayerID, perr.Error(), s.now())
			continue
		}
		if gerr := s.grantSeasonReward(ctx, row.PlayerID, row.BizID, rw); gerr != nil {
			metrics.ArenaSeasonRewardTotal.WithLabelValues("failed").Inc()
			_ = s.repo.FailSeasonReward(ctx, row.SeasonID, row.PlayerID, gerr.Error(), s.now())
			continue
		}
		metrics.ArenaSeasonRewardTotal.WithLabelValues("ok").Inc()
		_ = s.repo.CompleteSeasonReward(ctx, row.SeasonID, row.PlayerID, s.now())
	}
}
