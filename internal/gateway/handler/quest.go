package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetQuests 查询当前玩家周期任务及其本周期进度。
func (h *Handlers) GetQuests(c *gin.Context) {
	resp, err := h.Player.GetQuests(c.Request.Context(), &playerv1.GetQuestsRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	quests := make([]gin.H, 0, len(resp.GetQuests()))
	for _, q := range resp.GetQuests() {
		quests = append(quests, gin.H{
			"quest_id":    q.GetQuestId(),
			"name":        q.GetName(),
			"description": q.GetDescription(),
			"type":        q.GetType(),
			"target":      q.GetTarget(),
			"progress":    q.GetProgress(),
			"period":      q.GetPeriod(),
			"period_key":  q.GetPeriodKey(),
			"claimed":     q.GetClaimed(),
			"claimable":   q.GetClaimable(),
			"reward_json": q.GetRewardJson(),
			"jump":        q.GetJump(),
			"sort_order":  q.GetSortOrder(),
		})
	}
	httpx.OK(c, gin.H{"quests": quests})
}

// ClaimQuest 领取已完成任务的奖励。
func (h *Handlers) ClaimQuest(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	resp, err := h.Player.ClaimQuest(c.Request.Context(), &playerv1.ClaimQuestRequest{
		PlayerId: httpx.PlayerID(c),
		QuestId:  int32(id),
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetOk() {
		httpx.Fail(c, errcode.Conflict, resp.GetReason())
		return
	}
	httpx.OK(c, claimRewardJSON(resp))
}

// claimRewardJSON 统一构造任务/成就领奖响应，避免两处字段漂移。
func claimRewardJSON(resp *playerv1.ClaimRewardReply) gin.H {
	return gin.H{
		"ok":        true,
		"gold":      resp.GetGold(),
		"diamond":   resp.GetDiamond(),
		"exp":       resp.GetExp(),
		"items":     itemRewardsJSON(resp.GetItems()),
		"duplicate": resp.GetDuplicate(),
	}
}
