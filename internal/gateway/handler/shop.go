package handler

import (
	"github.com/gin-gonic/gin"

	shopv1 "ngame/api/gen/go/shop/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListShopProducts 查询虚拟商店商品与剩余限购次数。
func (h *Handlers) ListShopProducts(c *gin.Context) {
	resp, err := h.Shop.ListProducts(c.Request.Context(), &shopv1.ListProductsRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	products := make([]gin.H, 0, len(resp.GetProducts()))
	for _, p := range resp.GetProducts() {
		products = append(products, gin.H{
			"product_id":  p.GetProductId(),
			"name":        p.GetName(),
			"description": p.GetDescription(),
			"currency":    p.GetCurrency(),
			"price":       p.GetPrice(),
			"reward_json": p.GetRewardJson(),
			"limit_type":  p.GetLimitType(),
			"limit_count": p.GetLimitCount(),
			"remaining":   p.GetRemaining(),
			"start_at":    p.GetStartAt(),
			"end_at":      p.GetEndAt(),
			"sort_order":  p.GetSortOrder(),
		})
	}
	httpx.OK(c, gin.H{"products": products})
}

type buyShopProductReq struct {
	ProductID string `json:"product_id" binding:"required"`
	BizID     string `json:"biz_id" binding:"required"`
}

// BuyShopProduct 购买虚拟商品，biz_id 由客户端生成用于幂等。
func (h *Handlers) BuyShopProduct(c *gin.Context) {
	var req buyShopProductReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Shop.Buy(c.Request.Context(), &shopv1.BuyRequest{
		PlayerId:  httpx.PlayerID(c),
		ProductId: req.ProductID,
		BizId:     req.BizID,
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
		"ok":         true,
		"order_id":   resp.GetOrderId(),
		"status":     resp.GetStatus(),
		"product_id": resp.GetProductId(),
		"currency":   resp.GetCurrency(),
		"price":      resp.GetPrice(),
		"duplicate":  resp.GetDuplicate(),
	})
}

// GetShopOrder 查询当前玩家的虚拟商品订单。
func (h *Handlers) GetShopOrder(c *gin.Context) {
	resp, err := h.Shop.GetOrder(c.Request.Context(), &shopv1.GetOrderRequest{
		PlayerId: httpx.PlayerID(c),
		OrderId:  c.Param("id"),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"order_id":    resp.GetOrderId(),
		"player_id":   resp.GetPlayerId(),
		"product_id":  resp.GetProductId(),
		"currency":    resp.GetCurrency(),
		"price":       resp.GetPrice(),
		"reward_json": resp.GetRewardJson(),
		"status":      resp.GetStatus(),
		"reason":      resp.GetReason(),
		"created_at":  resp.GetCreatedAt(),
		"updated_at":  resp.GetUpdatedAt(),
	})
}
