package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetSignin 查询当前玩家今日签到状态与连续签到信息。
func (h *Handlers) GetSignin(c *gin.Context) {
	resp, err := h.Player.GetSignin(c.Request.Context(), &playerv1.GetSigninRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"enabled":            resp.GetEnabled(),
		"today":              resp.GetToday(),
		"signed_today":       resp.GetSignedToday(),
		"streak":             resp.GetStreak(),
		"cycle_days":         resp.GetCycleDays(),
		"day_index":          resp.GetDayIndex(),
		"daily_reward_json":  resp.GetDailyRewardJson(),
		"streak_reward_json": resp.GetStreakRewardJson(),
		"timezone":           resp.GetTimezone(),
		"signed_dates":       resp.GetSignedDates(),
	})
}

// Signin 执行当前玩家每日签到；业务拒绝（如活动关闭）返回 409。
func (h *Handlers) Signin(c *gin.Context) {
	resp, err := h.Player.Signin(c.Request.Context(), &playerv1.SigninRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetOk() {
		httpx.Fail(c, errcode.Conflict, resp.GetReason())
		return
	}
	httpx.OK(c, gin.H{
		"ok":        true,
		"date":      resp.GetDate(),
		"streak":    resp.GetStreak(),
		"day_index": resp.GetDayIndex(),
		"duplicate": resp.GetDuplicate(),
		"gold":      resp.GetGold(),
		"diamond":   resp.GetDiamond(),
		"exp":       resp.GetExp(),
		"items":     itemRewardsJSON(resp.GetItems()),
	})
}
