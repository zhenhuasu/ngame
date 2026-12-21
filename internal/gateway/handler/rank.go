package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetTop 获取关卡排行榜前 20 名。
func (h *Handlers) GetTop(c *gin.Context) {
	sid, err := strconv.Atoi(c.Param("stage_id"))
	if err != nil || sid <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage id")
		return
	}
	resp, err := h.Rank.GetTop(c.Request.Context(), &rankv1.GetTopRequest{
		StageId: int32(sid),
		Limit:   20,
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, gin.H{"player_id": e.GetPlayerId(), "score": e.GetScore()})
	}
	httpx.OK(c, gin.H{"entries": entries})
}
