package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/internal/rank/model"
	"ngame/internal/rank/store"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/reward"
)

// allowedModes 是赛季配置允许的模式集合，与 engine.Config.Mode 保持一致。
var allowedModes = map[string]struct{}{
	"normal":    {},
	"endless":   {},
	"challenge": {},
}

// CreateSeason 管理端创建赛季配置；reward_rules_json 与模式/关卡范围在写入前严格校验，
// 避免错误配置等到赛季结算时才暴露。
func (s *Service) CreateSeason(ctx context.Context, req *rankv1.CreateSeasonRequest) (*rankv1.CreateSeasonReply, error) {
	name := strings.TrimSpace(req.GetName())
	if name == "" || len(name) > 128 {
		return nil, status.Error(codes.InvalidArgument, "name required and must be <=128 bytes")
	}
	if req.GetStartAt() < 0 || req.GetEndAt() <= 0 || req.GetEndAt() <= req.GetStartAt() {
		return nil, status.Error(codes.InvalidArgument, "end_at must be > start_at and > 0")
	}
	if req.GetStageMin() < 0 || req.GetStageMax() < 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid stage range")
	}
	if (req.GetStageMin() == 0) != (req.GetStageMax() == 0) {
		return nil, status.Error(codes.InvalidArgument, "stage_min and stage_max must both be set or both zero")
	}
	if req.GetStageMin() > 0 && req.GetStageMax() < req.GetStageMin() {
		return nil, status.Error(codes.InvalidArgument, "stage_max must be >= stage_min")
	}
	modes, err := normalizeModes(req.GetModes())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	rules := strings.TrimSpace(req.GetRewardRulesJson())
	if _, err := reward.ParseRankRules(rules); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	topN := req.GetTopN()
	if topN <= 0 {
		topN = 100
	}
	if topN > 1000 {
		return nil, status.Error(codes.InvalidArgument, "top_n must be <=1000")
	}
	seasonID := req.GetSeasonId()
	if seasonID < 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid season_id")
	}
	if seasonID == 0 {
		seasonID = s.ids.Next()
	} else {
		existing, err := s.getSeason(ctx, seasonID)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query season failed", err)
		}
		if existing != nil {
			return nil, status.Error(codes.AlreadyExists, "season already exists")
		}
	}
	now := s.now()
	row := &model.Season{
		SeasonID:        seasonID,
		Name:            name,
		StartAt:         req.GetStartAt(),
		EndAt:           req.GetEndAt(),
		StageMin:        req.GetStageMin(),
		StageMax:        req.GetStageMax(),
		Modes:           modes,
		RewardRulesJSON: rules,
		TopN:            topN,
		Status:          model.SeasonStatusActive,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.repo.CreateSeason(ctx, row); err != nil {
		// 多实例并发创建同 ID 时唯一键兜底，回查确认后返回明确冲突错误。
		if existing, gerr := s.repo.GetSeason(ctx, seasonID); gerr == nil && existing != nil {
			return nil, status.Error(codes.AlreadyExists, "season already exists")
		}
		return nil, errs.Internal(ctx, s.logger, "create season failed", err)
	}
	s.mu.Lock()
	s.seasons[row.SeasonID] = row
	s.mu.Unlock()
	s.logger.Info("rank season created",
		zap.Int64("season_id", row.SeasonID),
		zap.String("name", row.Name),
		zap.Int64("start_at", row.StartAt),
		zap.Int64("end_at", row.EndAt))
	return &rankv1.CreateSeasonReply{Season: seasonInfo(row)}, nil
}

// UpdateSeasonStatus 管理端启用（active）或下架（disabled）赛季。
//
// 已结算赛季（settled）不允许变更，避免破坏结算快照与发奖状态；
// 下架后的赛季不参与 currentSeason 写榜与到期自动结算，可重新启用恢复。
// 更新成功后同步刷新本实例缓存，其他副本在 config_refresh_seconds 周期内可见。
func (s *Service) UpdateSeasonStatus(ctx context.Context, req *rankv1.UpdateSeasonStatusRequest) (*rankv1.UpdateSeasonStatusReply, error) {
	seasonID := req.GetSeasonId()
	if seasonID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "season_id required")
	}
	next := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	if next != model.SeasonStatusActive && next != model.SeasonStatusDisabled {
		return nil, status.Error(codes.InvalidArgument, "status must be active or disabled")
	}
	season, err := s.repo.GetSeason(ctx, seasonID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query season failed", err)
	}
	if season == nil {
		return nil, status.Error(codes.NotFound, "season not found")
	}
	if season.Status == model.SeasonStatusSettled {
		return nil, status.Error(codes.FailedPrecondition, "settled season cannot change status")
	}
	if season.Status == next {
		return &rankv1.UpdateSeasonStatusReply{Season: seasonInfo(season)}, nil
	}
	updated, err := s.repo.UpdateSeasonStatus(ctx, seasonID, next)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "update season status failed", err)
	}
	if !updated {
		// 条件更新未命中说明状态已被并发推进（通常是刚完成结算），按当前状态返回明确错误。
		latest, gerr := s.repo.GetSeason(ctx, seasonID)
		if gerr == nil && latest != nil && latest.Status == model.SeasonStatusSettled {
			return nil, status.Error(codes.FailedPrecondition, "settled season cannot change status")
		}
		return nil, status.Error(codes.Aborted, "season status changed concurrently, retry")
	}
	season.Status = next
	season.UpdatedAt = s.now()
	s.mu.Lock()
	s.seasons[season.SeasonID] = season
	s.mu.Unlock()
	s.logger.Info("rank season status updated",
		zap.Int64("season_id", seasonID),
		zap.String("status", next))
	return &rankv1.UpdateSeasonStatusReply{Season: seasonInfo(season)}, nil
}

// ListSeasons 返回赛季配置列表；active_only=true 时只返回当前时间窗内有效的活动赛季。
func (s *Service) ListSeasons(ctx context.Context, req *rankv1.ListSeasonsRequest) (*rankv1.ListSeasonsReply, error) {
	rows, err := s.repo.ListSeasons(ctx)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list seasons failed", err)
	}
	now := s.now().Unix()
	out := make([]*rankv1.SeasonInfo, 0, len(rows))
	for i := range rows {
		if req.GetActiveOnly() && !rows[i].IsActiveAt(now) {
			continue
		}
		out = append(out, seasonInfo(&rows[i]))
	}
	return &rankv1.ListSeasonsReply{Seasons: out}, nil
}

// GetSeasonRank 查询赛季多维榜：默认总星级榜，也支持关卡榜与模式榜。
// 返回玩家自身排名（ZREVRANK）以便客户端展示“我的排名”。
func (s *Service) GetSeasonRank(ctx context.Context, req *rankv1.GetSeasonRankRequest) (*rankv1.GetSeasonRankReply, error) {
	var season *model.Season
	var err error
	if req.GetSeasonId() > 0 {
		season, err = s.getSeason(ctx, req.GetSeasonId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query season failed", err)
		}
		if season == nil {
			return nil, status.Error(codes.NotFound, "season not found")
		}
	} else {
		season = s.currentSeason(s.now())
		if season == nil {
			return nil, status.Error(codes.NotFound, "no active season")
		}
	}
	key, _, err := seasonBoardKey(season.SeasonID, req.GetBoard(), req.GetStageId(), req.GetMode())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	limit := normalizeLimit(req.GetLimit(), 10)
	entries, err := s.backend.Top(ctx, key, limit)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query season rank failed", err)
	}
	out := make([]*rankv1.RankEntry, 0, len(entries))
	for i, e := range entries {
		rank := e.Rank
		if rank <= 0 {
			rank = int32(i + 1)
		}
		out = append(out, &rankv1.RankEntry{PlayerId: e.PlayerID, Score: e.Score, Rank: rank})
	}
	reply := &rankv1.GetSeasonRankReply{Season: seasonInfo(season), Entries: out}
	if req.GetPlayerId() > 0 {
		rank, score, err := s.backend.Self(ctx, key, req.GetPlayerId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query self rank failed", err)
		}
		reply.SelfPlayerId = req.GetPlayerId()
		reply.SelfRank = rank
		reply.SelfScore = score
	}
	return reply, nil
}

// ListSeasonSnapshots 分页查询赛季结算后保存的历史榜单快照。
func (s *Service) ListSeasonSnapshots(ctx context.Context, req *rankv1.ListSeasonSnapshotsRequest) (*rankv1.ListSeasonSnapshotsReply, error) {
	if req.GetSeasonId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "season_id required")
	}
	season, err := s.getSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query season failed", err)
	}
	if season == nil {
		return nil, status.Error(codes.NotFound, "season not found")
	}
	board, boardKey, err := snapshotBoard(req.GetBoard(), req.GetStageId(), req.GetMode())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	page := req.GetPage()
	if page <= 0 {
		page = 1
	}
	pageSize := req.GetPageSize()
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	rows, total, err := s.repo.ListSnapshots(ctx, season.SeasonID, board, boardKey, page, pageSize)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list season snapshots failed", err)
	}
	entries := make([]*rankv1.SnapshotEntry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, &rankv1.SnapshotEntry{
			Rank:     r.Rank,
			PlayerId: r.PlayerID,
			Score:    r.Score,
		})
	}
	return &rankv1.ListSeasonSnapshotsReply{
		Entries:  entries,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// seasonBoardKey 根据榜单维度拼出 Redis key。
func seasonBoardKey(seasonID int64, board rankv1.RankBoard, stageID int32, mode string) (string, string, error) {
	switch board {
	case rankv1.RankBoard_RANK_BOARD_STAGE:
		if stageID <= 0 {
			return "", "", fmt.Errorf("stage_id required for stage board")
		}
		return store.SeasonStageKey(seasonID, stageID), strconv.Itoa(int(stageID)), nil
	case rankv1.RankBoard_RANK_BOARD_MODE:
		m := normalizeMode(mode)
		if m == "" {
			return "", "", fmt.Errorf("mode required for mode board")
		}
		return store.SeasonModeKey(seasonID, m), m, nil
	default:
		return store.SeasonTotalStarsKey(seasonID), "", nil
	}
}

// snapshotBoard 把 proto 榜单维度转换为快照表字段。
func snapshotBoard(board rankv1.RankBoard, stageID int32, mode string) (string, string, error) {
	switch board {
	case rankv1.RankBoard_RANK_BOARD_STAGE:
		if stageID <= 0 {
			return "", "", fmt.Errorf("stage_id required for stage board")
		}
		return model.BoardStage, strconv.Itoa(int(stageID)), nil
	case rankv1.RankBoard_RANK_BOARD_MODE:
		m := normalizeMode(mode)
		if m == "" {
			return "", "", fmt.Errorf("mode required for mode board")
		}
		return model.BoardMode, m, nil
	default:
		return model.BoardTotalStars, "", nil
	}
}

// normalizeModes 校验并去重模式列表，结果以逗号分隔；空切片表示不限制模式。
func normalizeModes(raw []string) (string, error) {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		m := normalizeMode(item)
		if m == "" {
			continue
		}
		if _, ok := allowedModes[m]; !ok {
			return "", fmt.Errorf("unsupported mode: %s", m)
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return strings.Join(out, ","), nil
}
