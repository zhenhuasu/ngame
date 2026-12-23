package handler

import (
	"github.com/gin-gonic/gin"

	presencev1 "ngame/api/gen/go/presence/v1"
	"ngame/pkg/httpx"
)

// Heartbeat 上报当前玩家在线心跳。
//
// 玩家 ID 与 Region 均取自 JWT，不信任客户端传参；
// presence 在 Redis 故障时返回 recorded=false 但仍成功响应，网关不把在线统计故障暴露为主链路错误。
func (h *Handlers) Heartbeat(c *gin.Context) {
	resp, err := h.Presence.Heartbeat(c.Request.Context(), &presencev1.HeartbeatRequest{
		PlayerId: httpx.PlayerID(c),
		Region:   httpx.Region(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": resp.GetOk(), "recorded": resp.GetRecorded()})
}

// GetOnline 查询当前玩家所属 Region 与全服在线人数。
func (h *Handlers) GetOnline(c *gin.Context) {
	resp, err := h.Presence.GetOnline(c.Request.Context(), &presencev1.GetOnlineRequest{
		Region: httpx.Region(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"online":        resp.GetOnline(),
		"total_online":  resp.GetTotalOnline(),
		"region":        resp.GetRegion(),
		"peak":          resp.GetPeak(),
		"updated_at_ms": resp.GetUpdatedAtMs(),
		"stale":         resp.GetStale(),
	})
}

// GetPresenceStats 管理端查询全服与各 Region 在线人数、峰值及快照状态。
func (h *Handlers) GetPresenceStats(c *gin.Context) {
	resp, err := h.Presence.GetStats(c.Request.Context(), &presencev1.GetStatsRequest{})
	if err != nil {
		fail(c, err)
		return
	}
	regions := make([]gin.H, 0, len(resp.GetRegions()))
	for _, r := range resp.GetRegions() {
		regions = append(regions, gin.H{
			"region": r.GetRegion(),
			"online": r.GetOnline(),
			"peak":   r.GetPeak(),
		})
	}
	httpx.OK(c, gin.H{
		"total_online":  resp.GetTotalOnline(),
		"regions":       regions,
		"updated_at_ms": resp.GetUpdatedAtMs(),
		"stale":         resp.GetStale(),
	})
}
