package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetGuide 查询新手引导当前步骤与配置列表。
func (h *Handlers) GetGuide(c *gin.Context) {
	resp, err := h.Player.GetGuide(c.Request.Context(), &playerv1.GetGuideRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	steps := make([]gin.H, 0, len(resp.GetSteps()))
	for _, st := range resp.GetSteps() {
		steps = append(steps, gin.H{
			"step":        st.GetStep(),
			"title":       st.GetTitle(),
			"description": st.GetDescription(),
			"reward_json": st.GetRewardJson(),
			"completed":   st.GetCompleted(),
		})
	}
	httpx.OK(c, gin.H{
		"current_step": resp.GetCurrentStep(),
		"steps":        steps,
		"completed":    resp.GetCompleted(),
	})
}

type advanceGuideReq struct {
	Step int32 `json:"step"`
}

// AdvanceGuide 顺序推进新手引导；请求体可省略 step，由服务端推进到下一步。
func (h *Handlers) AdvanceGuide(c *gin.Context) {
	var req advanceGuideReq
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			httpx.Fail(c, errcode.InvalidArgument, err.Error())
			return
		}
	}
	resp, err := h.Player.AdvanceGuide(c.Request.Context(), &playerv1.AdvanceGuideRequest{
		PlayerId: httpx.PlayerID(c),
		Step:     req.Step,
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
		"step":      resp.GetStep(),
		"duplicate": resp.GetDuplicate(),
		"gold":      resp.GetGold(),
		"diamond":   resp.GetDiamond(),
		"exp":       resp.GetExp(),
		"items":     itemRewardsJSON(resp.GetItems()),
	})
}
