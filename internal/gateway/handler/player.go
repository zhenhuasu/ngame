package handler

import (
	"github.com/gin-gonic/gin"

	playerv1 "ngame/api/gen/go/player/v1"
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
