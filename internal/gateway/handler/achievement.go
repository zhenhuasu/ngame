package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetAchievements 查询当前玩家成就列表与累计进度。
func (h *Handlers) GetAchievements(c *gin.Context) {
	resp, err := h.Player.GetAchievements(c.Request.Context(), &playerv1.GetAchievementsRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	achievements := make([]gin.H, 0, len(resp.GetAchievements()))
	for _, a := range resp.GetAchievements() {
		achievements = append(achievements, gin.H{
			"achievement_id": a.GetAchievementId(),
			"name":           a.GetName(),
			"description":    a.GetDescription(),
			"type":           a.GetType(),
			"target":         a.GetTarget(),
			"progress":       a.GetProgress(),
			"claimed":        a.GetClaimed(),
			"claimable":      a.GetClaimable(),
			"reward_json":    a.GetRewardJson(),
			"jump":           a.GetJump(),
			"sort_order":     a.GetSortOrder(),
		})
	}
	httpx.OK(c, gin.H{"achievements": achievements})
}

// ClaimAchievement 领取已完成成就的奖励。
func (h *Handlers) ClaimAchievement(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	resp, err := h.Player.ClaimAchievement(c.Request.Context(), &playerv1.ClaimAchievementRequest{
		PlayerId:      httpx.PlayerID(c),
		AchievementId: int32(id),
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
