package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	battlev1 "ngame/api/gen/go/battle/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListRiskEvents 管理端查询风控事件，支持按 player_id 过滤与 limit 限制。
func (h *Handlers) ListRiskEvents(c *gin.Context) {
	var playerID int64
	if raw := c.Query("player_id"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			httpx.Fail(c, errcode.InvalidArgument, "invalid player_id")
			return
		}
		playerID = v
	}
	limit := int32(50)
	if raw := c.Query("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
			return
		}
		limit = int32(v)
	}
	resp, err := h.Battle.ListRiskEvents(c.Request.Context(), &battlev1.ListRiskEventsRequest{
		PlayerId: playerID,
		Limit:    limit,
	})
	if err != nil {
		fail(c, err)
		return
	}
	events := make([]gin.H, 0, len(resp.GetEvents()))
	for _, e := range resp.GetEvents() {
		events = append(events, gin.H{
			"id":         e.GetId(),
			"event_type": e.GetEventType(),
			"player_id":  e.GetPlayerId(),
			"battle_id":  e.GetBattleId(),
			"severity":   e.GetSeverity(),
			"detail":     e.GetDetail(),
			"created_at": e.GetCreatedAt(),
		})
	}
	httpx.OK(c, gin.H{"events": events})
}
