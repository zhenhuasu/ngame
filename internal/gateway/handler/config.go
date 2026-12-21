package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetStage 获取关卡配置。
func (h *Handlers) GetStage(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage id")
		return
	}
	resp, err := h.Config.GetStage(c.Request.Context(), &configv1.GetStageRequest{StageId: int32(id)})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, resp)
}
