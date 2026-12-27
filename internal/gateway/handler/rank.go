package handler

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetTop 获取关卡排行榜前 N 名（默认 20）。
//
// 兼容阶段一 GET /api/v1/rank/:stage_id；新增可选 query：
//   - season：指定赛季 ID，缺省 0 表示当前赛季（无赛季配置时由服务端回退旧榜）
//   - limit：返回条数，服务端上限 100
//
// 登录玩家会自动附带自身排名与分数，避免客户端只拿到前 N 名看不到自己。
func (h *Handlers) GetTop(c *gin.Context) {
	sid, err := strconv.Atoi(c.Param("stage_id"))
	if err != nil || sid <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage id")
		return
	}
	season, err := parseOptionalInt64(c.Query("season"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 20)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	resp, err := h.Rank.GetTop(c.Request.Context(), &rankv1.GetTopRequest{
		StageId:  int32(sid),
		Limit:    limit,
		SeasonId: season,
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, gin.H{"player_id": e.GetPlayerId(), "score": e.GetScore(), "rank": e.GetRank()})
	}
	httpx.OK(c, gin.H{
		"entries":        entries,
		"season_id":      resp.GetSeasonId(),
		"self_player_id": resp.GetSelfPlayerId(),
		"self_rank":      resp.GetSelfRank(),
		"self_score":     resp.GetSelfScore(),
	})
}

// ListRankSeasons 查询赛季配置列表，?active=1/true 时只返回当前生效赛季。
func (h *Handlers) ListRankSeasons(c *gin.Context) {
	activeOnly := false
	switch strings.ToLower(strings.TrimSpace(c.Query("active"))) {
	case "1", "true", "yes":
		activeOnly = true
	}
	resp, err := h.Rank.ListSeasons(c.Request.Context(), &rankv1.ListSeasonsRequest{ActiveOnly: activeOnly})
	if err != nil {
		fail(c, err)
		return
	}
	seasons := make([]gin.H, 0, len(resp.GetSeasons()))
	for _, s := range resp.GetSeasons() {
		seasons = append(seasons, seasonJSON(s))
	}
	httpx.OK(c, gin.H{"seasons": seasons})
}

// GetSeasonRank 查询赛季多维榜：总星级榜（默认）、关卡榜或模式榜，并返回登录玩家自身排名。
//
// board 支持 total_stars/stage/mode；stage 榜必须带 stage_id，mode 榜必须带 mode。
func (h *Handlers) GetSeasonRank(c *gin.Context) {
	seasonID, err := strconv.ParseInt(c.Param("season_id"), 10, 64)
	if err != nil || seasonID <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	board, err := parseBoard(c.Query("board"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	stageID, err := parseOptionalInt32(c.Query("stage_id"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage_id")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 10)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	resp, err := h.Rank.GetSeasonRank(c.Request.Context(), &rankv1.GetSeasonRankRequest{
		SeasonId: seasonID,
		Board:    board,
		StageId:  stageID,
		Mode:     c.Query("mode"),
		Limit:    limit,
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, gin.H{"player_id": e.GetPlayerId(), "score": e.GetScore(), "rank": e.GetRank()})
	}
	httpx.OK(c, gin.H{
		"season":         seasonJSON(resp.GetSeason()),
		"entries":        entries,
		"self_player_id": resp.GetSelfPlayerId(),
		"self_rank":      resp.GetSelfRank(),
		"self_score":     resp.GetSelfScore(),
	})
}

// ListSeasonSnapshots 分页查询赛季结算落库的历史榜单快照。
func (h *Handlers) ListSeasonSnapshots(c *gin.Context) {
	seasonID, err := strconv.ParseInt(c.Param("season_id"), 10, 64)
	if err != nil || seasonID <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	board, err := parseBoard(c.Query("board"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	stageID, err := parseOptionalInt32(c.Query("stage_id"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage_id")
		return
	}
	page, err := parseOptionalInt32(c.Query("page"), 1)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid page")
		return
	}
	pageSize, err := parseOptionalInt32(c.Query("page_size"), 20)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid page_size")
		return
	}
	resp, err := h.Rank.ListSeasonSnapshots(c.Request.Context(), &rankv1.ListSeasonSnapshotsRequest{
		SeasonId: seasonID,
		Board:    board,
		StageId:  stageID,
		Mode:     c.Query("mode"),
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, gin.H{"rank": e.GetRank(), "player_id": e.GetPlayerId(), "score": e.GetScore()})
	}
	httpx.OK(c, gin.H{
		"entries":   entries,
		"total":     resp.GetTotal(),
		"page":      resp.GetPage(),
		"page_size": resp.GetPageSize(),
	})
}

type createRankSeasonReq struct {
	SeasonID        int64    `json:"season_id"`
	Name            string   `json:"name" binding:"required"`
	StartAt         int64    `json:"start_at"`
	EndAt           int64    `json:"end_at" binding:"required"`
	StageMin        int32    `json:"stage_min"`
	StageMax        int32    `json:"stage_max"`
	Modes           []string `json:"modes"`
	RewardRulesJSON string   `json:"reward_rules_json"`
	TopN            int32    `json:"top_n"`
}

// CreateRankSeason 管理端创建赛季配置，并记录结构化审计日志（不打印 token 明文）。
func (h *Handlers) CreateRankSeason(c *gin.Context) {
	var req createRankSeasonReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Rank.CreateSeason(c.Request.Context(), &rankv1.CreateSeasonRequest{
		SeasonId:        req.SeasonID,
		Name:            req.Name,
		StartAt:         req.StartAt,
		EndAt:           req.EndAt,
		StageMin:        req.StageMin,
		StageMax:        req.StageMax,
		Modes:           req.Modes,
		RewardRulesJson: req.RewardRulesJSON,
		TopN:            req.TopN,
	})
	if err != nil {
		h.recordAudit(c, "create_rank_season", "rank_season", req.SeasonID, map[string]any{
			"name": req.Name,
		}, err)
		fail(c, err)
		return
	}
	auditLog(c, h.Logger, "create_rank_season",
		zap.Int64("season_id", resp.GetSeason().GetSeasonId()),
		zap.String("name", req.Name),
		zap.Int64("start_at", req.StartAt),
		zap.Int64("end_at", req.EndAt),
		zap.Int32("top_n", req.TopN))
	h.recordAudit(c, "create_rank_season", "rank_season", resp.GetSeason().GetSeasonId(), map[string]any{
		"name": req.Name, "start_at": req.StartAt, "end_at": req.EndAt,
		"modes": req.Modes, "top_n": req.TopN,
	}, nil)
	httpx.OK(c, gin.H{"season": seasonJSON(resp.GetSeason())})
}

type updateRankSeasonStatusReq struct {
	Status string `json:"status" binding:"required"`
}

// UpdateRankSeasonStatus 管理端启用/下架赛季（active/disabled），并记录结构化审计日志。
func (h *Handlers) UpdateRankSeasonStatus(c *gin.Context) {
	seasonID, err := strconv.ParseInt(c.Param("season_id"), 10, 64)
	if err != nil || seasonID <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	var req updateRankSeasonStatusReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Rank.UpdateSeasonStatus(c.Request.Context(), &rankv1.UpdateSeasonStatusRequest{
		SeasonId: seasonID,
		Status:   req.Status,
	})
	if err != nil {
		h.recordAudit(c, "update_rank_season_status", "rank_season", seasonID, map[string]any{
			"status": req.Status,
		}, err)
		fail(c, err)
		return
	}
	auditLog(c, h.Logger, "update_rank_season_status",
		zap.Int64("season_id", seasonID),
		zap.String("status", resp.GetSeason().GetStatus()))
	h.recordAudit(c, "update_rank_season_status", "rank_season", seasonID, map[string]any{
		"status": resp.GetSeason().GetStatus(),
	}, nil)
	httpx.OK(c, gin.H{"season": seasonJSON(resp.GetSeason())})
}

// SettleRankSeason 管理端手动触发已结束赛季结算，与后台结算任务共用幂等流程。
func (h *Handlers) SettleRankSeason(c *gin.Context) {
	seasonID, err := strconv.ParseInt(c.Param("season_id"), 10, 64)
	if err != nil || seasonID <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	resp, err := h.Rank.SettleSeason(c.Request.Context(), &rankv1.SettleSeasonRequest{SeasonId: seasonID})
	if err != nil {
		h.recordAudit(c, "settle_rank_season", "rank_season", seasonID, map[string]any{}, err)
		fail(c, err)
		return
	}
	auditLog(c, h.Logger, "settle_rank_season",
		zap.Int64("season_id", seasonID),
		zap.Bool("ok", resp.GetOk()),
		zap.Int32("rewarded", resp.GetRewarded()),
		zap.Int32("snapshot_rows", resp.GetSnapshotRows()),
		zap.String("reason", resp.GetReason()))
	h.recordAudit(c, "settle_rank_season", "rank_season", seasonID, map[string]any{
		"rewarded": resp.GetRewarded(), "snapshot_rows": resp.GetSnapshotRows(),
		"reason": resp.GetReason(),
	}, nil)
	httpx.OK(c, gin.H{
		"ok":            resp.GetOk(),
		"rewarded":      resp.GetRewarded(),
		"snapshot_rows": resp.GetSnapshotRows(),
		"reason":        resp.GetReason(),
	})
}

// seasonJSON 将 proto 赛季信息转换为对外 JSON 结构。
func seasonJSON(s *rankv1.SeasonInfo) gin.H {
	if s == nil {
		return nil
	}
	return gin.H{
		"season_id":         s.GetSeasonId(),
		"name":              s.GetName(),
		"start_at":          s.GetStartAt(),
		"end_at":            s.GetEndAt(),
		"stage_min":         s.GetStageMin(),
		"stage_max":         s.GetStageMax(),
		"modes":             s.GetModes(),
		"reward_rules_json": s.GetRewardRulesJson(),
		"top_n":             s.GetTopN(),
		"status":            s.GetStatus(),
		"settled_at":        s.GetSettledAt(),
	}
}

// parseOptionalInt64 解析可选 int64 query；空串返回 0。
func parseOptionalInt64(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

// parseOptionalInt32 解析可选 int32 query；空串返回默认值。
func parseOptionalInt32(raw string, def int32) (int32, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, err
	}
	return int32(v), nil
}

// parseBoard 解析榜单维度 query，兼容空串/别名。
func parseBoard(raw string) (rankv1.RankBoard, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "total", "total_stars":
		return rankv1.RankBoard_RANK_BOARD_TOTAL_STARS, nil
	case "stage":
		return rankv1.RankBoard_RANK_BOARD_STAGE, nil
	case "mode":
		return rankv1.RankBoard_RANK_BOARD_MODE, nil
	default:
		return rankv1.RankBoard_RANK_BOARD_TOTAL_STARS, errcode.New(errcode.InvalidArgument, "unsupported board: "+raw)
	}
}
