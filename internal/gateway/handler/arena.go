package handler

import (
	"github.com/gin-gonic/gin"

	arenav1 "ngame/api/gen/go/arena/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// arenaUnavailable 在未装配 arena 客户端时快速失败，返回统一服务不可用错误。
func (h *Handlers) arenaUnavailable(c *gin.Context) bool {
	if h.Arena != nil {
		return false
	}
	httpx.Fail(c, errcode.Internal, "service unavailable")
	return true
}

// GetArenaStatus 返回当前赛季信息、玩家积分排名、每日次数与当前防守阵容。
func (h *Handlers) GetArenaStatus(c *gin.Context) {
	seasonID, err := parseOptionalInt64(c.Query("season_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.GetStatus(c.Request.Context(), &arenav1.GetStatusRequest{
		PlayerId: httpx.PlayerID(c), SeasonId: seasonID,
	})
	okSocial(c, resp, err)
}

// GetArenaDefense 查询玩家当前赛季生效的防守阵容快照。
func (h *Handlers) GetArenaDefense(c *gin.Context) {
	seasonID, err := parseOptionalInt64(c.Query("season_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.GetDefense(c.Request.Context(), &arenav1.GetDefenseRequest{
		PlayerId: httpx.PlayerID(c), SeasonId: seasonID,
	})
	okSocial(c, resp, err)
}

// saveArenaDefenseReq 是保存防守阵容的请求体；塔等级由服务端按库存真实数据填充，
// 因此客户端只提交槽位与塔配置 ID，避免伪造等级。
type saveArenaDefenseTowerReq struct {
	SlotID  int32 `json:"slot_id"`
	TowerID int32 `json:"tower_id"`
	Level   int32 `json:"level"`
}

type saveArenaDefenseReq struct {
	SeasonID int64                      `json:"season_id"`
	StageID  int32                      `json:"stage_id"`
	Towers   []saveArenaDefenseTowerReq `json:"towers"`
	SkillIDs []int32                    `json:"skill_ids"`
}

// SaveArenaDefense 保存玩家新的防守阵容版本。
func (h *Handlers) SaveArenaDefense(c *gin.Context) {
	var req saveArenaDefenseReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	towers := make([]*arenav1.DefenseTower, 0, len(req.Towers))
	for _, t := range req.Towers {
		towers = append(towers, &arenav1.DefenseTower{
			SlotId: t.SlotID, TowerId: t.TowerID, Level: t.Level,
		})
	}
	resp, err := h.Arena.SaveDefense(c.Request.Context(), &arenav1.SaveDefenseRequest{
		PlayerId: httpx.PlayerID(c), SeasonId: req.SeasonID, StageId: req.StageID,
		Towers: towers, SkillIds: req.SkillIDs,
	})
	okSocial(c, resp, err)
}

// ListArenaOpponents 返回可挑战的对手列表及防守阵容摘要。
func (h *Handlers) ListArenaOpponents(c *gin.Context) {
	seasonID, err := parseOptionalInt64(c.Query("season_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.ListOpponents(c.Request.Context(), &arenav1.ListOpponentsRequest{
		PlayerId: httpx.PlayerID(c), SeasonId: seasonID, Limit: limit,
	})
	okSocial(c, resp, err)
}

// startArenaChallengeReq 是开始竞技场挑战的请求体。
type startArenaChallengeReq struct {
	OpponentID int64 `json:"opponent_id" binding:"required"`
	SeasonID   int64 `json:"season_id"`
}

// StartArenaChallenge 扣减每日次数、锁定有效配置并创建竞技场战斗。
func (h *Handlers) StartArenaChallenge(c *gin.Context) {
	var req startArenaChallengeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.StartChallenge(c.Request.Context(), &arenav1.StartChallengeRequest{
		PlayerId: httpx.PlayerID(c), OpponentId: req.OpponentID, SeasonId: req.SeasonID,
	})
	okSocial(c, resp, err)
}

// GetArenaChallenge 查询单场挑战结果；仅进攻方或防守方可查看。
func (h *Handlers) GetArenaChallenge(c *gin.Context) {
	challengeID, ok := parseID(c, "challenge_id")
	if !ok {
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.GetChallenge(c.Request.Context(), &arenav1.GetChallengeRequest{
		PlayerId: httpx.PlayerID(c), ChallengeId: challengeID,
	})
	okSocial(c, resp, err)
}

// ListArenaReports 查询玩家作为进攻方/防守方的历史战报。
func (h *Handlers) ListArenaReports(c *gin.Context) {
	seasonID, err := parseOptionalInt64(c.Query("season_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.ListReports(c.Request.Context(), &arenav1.ListReportsRequest{
		PlayerId: httpx.PlayerID(c), SeasonId: seasonID,
		Role: c.Query("role"), Limit: limit,
	})
	okSocial(c, resp, err)
}

// GetArenaRank 返回赛季积分排行榜及玩家自身排名。
func (h *Handlers) GetArenaRank(c *gin.Context) {
	seasonID, err := parseOptionalInt64(c.Query("season_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid season_id")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	resp, err := h.Arena.GetRank(c.Request.Context(), &arenav1.GetRankRequest{
		SeasonId: seasonID, Limit: limit, PlayerId: httpx.PlayerID(c),
	})
	okSocial(c, resp, err)
}

// ===== 管理端竞技场赛季运营 =====

// adminArenaOperator 从管理员认证上下文提取 operator_id/operator/request_id，
// 供 arena 服务二次鉴权与记录真实操作人审计。
func adminArenaOperator(c *gin.Context) (int64, string, string) {
	meta := adminAuditMeta(c)
	return meta.GetOperatorId(), meta.GetOperator(), meta.GetRequestId()
}

// adminCreateArenaSeasonReq 是管理端创建赛季的请求体。
type adminCreateArenaSeasonReq struct {
	SeasonID         int64  `json:"season_id"`
	Name             string `json:"name" binding:"required"`
	StartAt          int64  `json:"start_at" binding:"required"`
	EndAt            int64  `json:"end_at" binding:"required"`
	StageID          int32  `json:"stage_id" binding:"required"`
	DailyChallenges  int32  `json:"daily_challenges"`
	WinPoints        int32  `json:"win_points"`
	LosePoints       int32  `json:"lose_points"`
	DefenseWinPoints int32  `json:"defense_win_points"`
	DefenseDailyCap  int32  `json:"defense_daily_cap"`
	RewardRulesJSON  string `json:"reward_rules_json"`
	TopN             int32  `json:"top_n"`
}

// AdminCreateArenaSeason 管理端创建竞技场赛季并记录审计。
func (h *Handlers) AdminCreateArenaSeason(c *gin.Context) {
	var req adminCreateArenaSeasonReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	operatorID, operator, requestID := adminArenaOperator(c)
	resp, err := h.Arena.AdminCreateSeason(c.Request.Context(), &arenav1.AdminCreateSeasonRequest{
		SeasonId: req.SeasonID, Name: req.Name, StartAt: req.StartAt, EndAt: req.EndAt,
		StageId: req.StageID, DailyChallenges: req.DailyChallenges,
		WinPoints: req.WinPoints, LosePoints: req.LosePoints,
		DefenseWinPoints: req.DefenseWinPoints, DefenseDailyCap: req.DefenseDailyCap,
		RewardRulesJson: req.RewardRulesJSON, TopN: req.TopN,
		Operator: operator, OperatorId: operatorID, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

// adminArenaStatusReq 是管理端启停赛季的请求体。
type adminArenaStatusReq struct {
	Status string `json:"status" binding:"required"`
}

// AdminUpdateArenaSeasonStatus 管理端启用或下架赛季。
func (h *Handlers) AdminUpdateArenaSeasonStatus(c *gin.Context) {
	seasonID, ok := parseID(c, "season_id")
	if !ok {
		return
	}
	var req adminArenaStatusReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	operatorID, operator, requestID := adminArenaOperator(c)
	resp, err := h.Arena.AdminUpdateSeasonStatus(c.Request.Context(), &arenav1.AdminUpdateSeasonStatusRequest{
		SeasonId: seasonID, Status: req.Status,
		Operator: operator, OperatorId: operatorID, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

// AdminSettleArenaSeason 管理端手动结算已结束的赛季。
func (h *Handlers) AdminSettleArenaSeason(c *gin.Context) {
	seasonID, ok := parseID(c, "season_id")
	if !ok {
		return
	}
	if h.arenaUnavailable(c) {
		return
	}
	operatorID, operator, requestID := adminArenaOperator(c)
	resp, err := h.Arena.AdminSettleSeason(c.Request.Context(), &arenav1.AdminSettleSeasonRequest{
		SeasonId: seasonID, Operator: operator, OperatorId: operatorID, RequestId: requestID,
	})
	okSocial(c, resp, err)
}

// AdminListArenaSeasons 管理端查询竞技场赛季列表。
func (h *Handlers) AdminListArenaSeasons(c *gin.Context) {
	activeOnly := c.Query("active_only") == "true" || c.Query("active_only") == "1"
	if h.arenaUnavailable(c) {
		return
	}
	operatorID, operator, _ := adminArenaOperator(c)
	resp, err := h.Arena.AdminListSeasons(c.Request.Context(), &arenav1.AdminListSeasonsRequest{
		ActiveOnly: activeOnly, Operator: operator, OperatorId: operatorID,
	})
	okSocial(c, resp, err)
}
