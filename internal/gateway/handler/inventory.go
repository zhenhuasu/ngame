package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	"ngame/pkg/errcode"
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

type upgradeTowerReq struct {
	BizID string `json:"biz_id" binding:"required"`
}

// UpgradeTower 解锁或升级防御塔，扣费与 biz_id 幂等由 inventory 服务保证。
func (h *Handlers) UpgradeTower(c *gin.Context) {
	towerID, err := strconv.Atoi(c.Param("id"))
	if err != nil || towerID <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid tower id")
		return
	}
	var req upgradeTowerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Inventory.UpgradeTower(c.Request.Context(), &inventoryv1.UpgradeTowerRequest{
		PlayerId: httpx.PlayerID(c),
		TowerId:  int32(towerID),
		BizId:    req.BizID,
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
		"level":     resp.GetLevel(),
		"cost":      resp.GetCost(),
		"currency":  resp.GetCurrency(),
		"duplicate": resp.GetDuplicate(),
	})
}

type useItemReq struct {
	ItemID int32  `json:"item_id" binding:"required"`
	Count  int64  `json:"count"`
	BizID  string `json:"biz_id" binding:"required"`
}

// UseItem 使用道具并按配置发放效果奖励。
func (h *Handlers) UseItem(c *gin.Context) {
	var req useItemReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	count := req.Count
	if count <= 0 {
		count = 1
	}
	resp, err := h.Inventory.UseItem(c.Request.Context(), &inventoryv1.UseItemRequest{
		PlayerId: httpx.PlayerID(c),
		ItemId:   req.ItemID,
		Count:    count,
		BizId:    req.BizID,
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
		"remaining": resp.GetRemaining(),
		"gold":      resp.GetGold(),
		"diamond":   resp.GetDiamond(),
		"items":     items,
		"duplicate": resp.GetDuplicate(),
	})
}
