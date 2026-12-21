package handler

import (
	"github.com/gin-gonic/gin"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	"ngame/pkg/httpx"
)

// GetInventory 查询当前玩家背包。
func (h *Handlers) GetInventory(c *gin.Context) {
	resp, err := h.Inventory.GetInventory(c.Request.Context(), &inventoryv1.GetInventoryRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	items := make([]gin.H, 0, len(resp.GetItems()))
	for _, it := range resp.GetItems() {
		items = append(items, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
	}
	httpx.OK(c, gin.H{"items": items})
}

// GetTowers 查询当前玩家已解锁防御塔。
func (h *Handlers) GetTowers(c *gin.Context) {
	resp, err := h.Inventory.GetTowers(c.Request.Context(), &inventoryv1.GetTowersRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	towers := make([]gin.H, 0, len(resp.GetTowers()))
	for _, t := range resp.GetTowers() {
		towers = append(towers, gin.H{"tower_id": t.GetTowerId(), "level": t.GetLevel()})
	}
	httpx.OK(c, gin.H{"towers": towers})
}
