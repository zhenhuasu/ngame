package handler

import (
	"github.com/gin-gonic/gin"

	battlev1 "ngame/api/gen/go/battle/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

type startBattleReq struct {
	StageID int32 `json:"stage_id" binding:"required"`
	// AssistPlayerID 非零时借用好友/公会成员防御塔；需 social.assist 功能开关开启。
	AssistPlayerID int64 `json:"assist_player_id"`
}

// StartBattle 开局，返回 seed 与关卡配置。
func (h *Handlers) StartBattle(c *gin.Context) {
	var req startBattleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if req.AssistPlayerID < 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid assist_player_id")
		return
	}
	if req.AssistPlayerID > 0 {
		if h.Governance == nil || !h.Governance.FeatureEnabled(c.Request.Context(), "social.assist", httpx.Region(c), httpx.PlayerID(c)) {
			httpx.Fail(c, errcode.Forbidden, "social assist feature disabled")
			return
		}
	}
	resp, err := h.Battle.Start(c.Request.Context(), &battlev1.StartRequest{
		PlayerId:       httpx.PlayerID(c),
		StageId:        req.StageID,
		AssistPlayerId: req.AssistPlayerID,
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"battle_id":      resp.GetBattleId(),
		"seed":           resp.GetSeed(),
		"config_version": resp.GetConfigVersion(),
		"engine_version": resp.GetEngineVersion(),
		"config_json":    resp.GetConfigJson(),
	})
}

type settleAction struct {
	Tick   int32 `json:"tick"`
	Type   int32 `json:"type" binding:"required"`
	SlotID int32 `json:"slot_id"`
	Param  int32 `json:"param"`
	// 技能指向类操作的目标定点坐标，旧客户端不传按 0 处理。
	TargetX int64 `json:"target_x"`
	TargetY int64 `json:"target_y"`
}

type settleResult struct {
	Won    bool  `json:"won"`
	Stars  int32 `json:"stars"`
	Killed int32 `json:"killed"`
	Leaked int32 `json:"leaked"`
	BaseHP int64 `json:"base_hp"`
	Ticks  int32 `json:"ticks"`
	Gold   int64 `json:"gold"`
	// 竞技场结算摘要字段；普通战斗不传时为 0，不影响既有客户端。
	DestroyedTowers int32 `json:"destroyed_towers"`
	DefenseBaseHP   int64 `json:"defense_base_hp"`
}

type settleBattleReq struct {
	BattleID      string         `json:"battle_id" binding:"required"`
	Actions       []settleAction `json:"actions"`
	ClaimedResult settleResult   `json:"claimed_result"`
}

// SettleBattle 上报操作序列与声称结果，服务端重放校验。
func (h *Handlers) SettleBattle(c *gin.Context) {
	var req settleBattleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	actions := make([]*battlev1.Action, 0, len(req.Actions))
	for _, a := range req.Actions {
		actions = append(actions, &battlev1.Action{
			Tick:    a.Tick,
			Type:    a.Type,
			SlotId:  a.SlotID,
			Param:   a.Param,
			TargetX: a.TargetX,
			TargetY: a.TargetY,
		})
	}
	resp, err := h.Battle.Settle(c.Request.Context(), &battlev1.SettleRequest{
		BattleId: req.BattleID,
		PlayerId: httpx.PlayerID(c),
		Actions:  actions,
		ClaimedResult: &battlev1.Result{
			Won:    req.ClaimedResult.Won,
			Stars:  req.ClaimedResult.Stars,
			Killed: req.ClaimedResult.Killed,
			Leaked: req.ClaimedResult.Leaked,
			BaseHp: req.ClaimedResult.BaseHP,
			Ticks:  req.ClaimedResult.Ticks,
			Gold:   req.ClaimedResult.Gold,
			// 竞技场结算需要逐项比对拆塔数与防守基地剩余血量，漏传会导致合法结果被判定不一致。
			DestroyedTowers: req.ClaimedResult.DestroyedTowers,
			DefenseBaseHp:   req.ClaimedResult.DefenseBaseHP,
		},
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetVerified() {
		httpx.Fail(c, errcode.InvalidArgument, "battle verification failed: "+resp.GetReason())
		return
	}
	out := gin.H{"verified": true, "stars": resp.GetStars()}
	if resp.GetWon() || resp.GetDestroyedTowers() > 0 || resp.GetDefenseBaseHp() > 0 {
		// 仅竞技场携带战斗摘要，避免给普通战斗接口增加无意义字段。
		out["won"] = resp.GetWon()
		out["destroyed_towers"] = resp.GetDestroyedTowers()
		out["defense_base_hp"] = resp.GetDefenseBaseHp()
	}
	httpx.OK(c, out)
}

// GetBattle 查询战斗状态。
func (h *Handlers) GetBattle(c *gin.Context) {
	resp, err := h.Battle.GetBattle(c.Request.Context(), &battlev1.GetBattleRequest{
		BattleId: c.Param("id"),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"status": resp.GetStatus()})
}
