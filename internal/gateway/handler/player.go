package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetProfile 查询当前玩家资料。玩家 ID 来自 JWT，不信任客户端传参。
func (h *Handlers) GetProfile(c *gin.Context) {
	resp, err := h.Player.GetProfile(c.Request.Context(), &playerv1.GetProfileRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, resp)
}

// GetProgress 查询当前玩家全部关卡进度与奖励领取记录。
func (h *Handlers) GetProgress(c *gin.Context) {
	resp, err := h.Player.GetProgress(c.Request.Context(), &playerv1.GetProgressRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	progresses := make([]gin.H, 0, len(resp.GetProgresses()))
	for _, p := range resp.GetProgresses() {
		progresses = append(progresses, gin.H{
			"stage_id":   p.GetStageId(),
			"stars":      p.GetStars(),
			"best_ticks": p.GetBestTicks(),
		})
	}
	claims := make([]gin.H, 0, len(resp.GetClaims()))
	for _, cl := range resp.GetClaims() {
		claims = append(claims, gin.H{
			"stage_id":   cl.GetStageId(),
			"claim_type": cl.GetClaimType(),
		})
	}
	httpx.OK(c, gin.H{"progresses": progresses, "claims": claims})
}

type claimStageRewardReq struct {
	ClaimType string `json:"claim_type" binding:"required"`
}

// ClaimStageReward 领取关卡首通/星级奖励。
func (h *Handlers) ClaimStageReward(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req claimStageRewardReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Player.ClaimStageReward(c.Request.Context(), &playerv1.ClaimStageRewardRequest{
		PlayerId:  httpx.PlayerID(c),
		StageId:   int32(id),
		ClaimType: req.ClaimType,
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetOk() {
		httpx.Fail(c, errcode.Conflict, resp.GetReason())
		return
	}
	items := make([]gin.H, 0, len(resp.GetItems()))
	for _, it := range resp.GetItems() {
		items = append(items, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
	}
	httpx.OK(c, gin.H{
		"ok":        true,
		"gold":      resp.GetGold(),
		"diamond":   resp.GetDiamond(),
		"exp":       resp.GetExp(),
		"items":     items,
		"duplicate": resp.GetDuplicate(),
	})
}

type updateProfileReq struct {
	Nickname *string `json:"nickname"`
	Avatar   *string `json:"avatar"`
}

// UpdateProfile 修改当前玩家昵称/头像；字段缺省表示不修改，avatar 传空串表示清空。
func (h *Handlers) UpdateProfile(c *gin.Context) {
	var req updateProfileReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if req.Nickname == nil && req.Avatar == nil {
		httpx.Fail(c, errcode.InvalidArgument, "nickname or avatar required")
		return
	}
	updateReq := &playerv1.UpdateProfileRequest{
		PlayerId: httpx.PlayerID(c),
	}
	if req.Nickname != nil {
		updateReq.HasNickname = true
		updateReq.Nickname = *req.Nickname
	}
	if req.Avatar != nil {
		updateReq.HasAvatar = true
		updateReq.Avatar = *req.Avatar
	}
	resp, err := h.Player.UpdateProfile(c.Request.Context(), updateReq)
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, resp)
}
