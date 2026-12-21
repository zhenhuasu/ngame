package handler

import (
	"github.com/gin-gonic/gin"

	paymentv1 "ngame/api/gen/go/payment/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

type createOrderReq struct {
	ProductID string `json:"product_id" binding:"required"`
}

func orderJSON(o *paymentv1.OrderReply) gin.H {
	return gin.H{
		"order_id":   o.GetOrderId(),
		"player_id":  o.GetPlayerId(),
		"product_id": o.GetProductId(),
		"amount":     o.GetAmount(),
		"gold":       o.GetGold(),
		"status":     o.GetStatus(),
		"channel":    o.GetChannel(),
		"created_at": o.GetCreatedAt(),
		"paid_at":    o.GetPaidAt(),
	}
}

// CreateOrder 创建充值订单。
func (h *Handlers) CreateOrder(c *gin.Context) {
	var req createOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Payment.CreateOrder(c.Request.Context(), &paymentv1.CreateOrderRequest{
		PlayerId:  httpx.PlayerID(c),
		ProductId: req.ProductID,
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, orderJSON(resp))
}

type notifyReq struct {
	OrderID   string `json:"order_id" binding:"required"`
	Amount    int64  `json:"amount" binding:"required"`
	Signature string `json:"signature" binding:"required"`
}

// PaymentNotify 接收支付渠道回调。走渠道签名校验，不经过 JWT。
func (h *Handlers) PaymentNotify(c *gin.Context) {
	var req notifyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Payment.Notify(c.Request.Context(), &paymentv1.NotifyRequest{
		OrderId:   req.OrderID,
		Amount:    req.Amount,
		Signature: req.Signature,
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetOk() {
		httpx.Fail(c, errcode.Conflict, resp.GetReason())
		return
	}
	httpx.OK(c, gin.H{"ok": true, "status": resp.GetStatus()})
}

type mockPayReq struct {
	OrderID string `json:"order_id" binding:"required"`
}

// MockPay 是 Mock 渠道的模拟支付入口：服务端代签回调并复用真实校验流程。
func (h *Handlers) MockPay(c *gin.Context) {
	var req mockPayReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Payment.MockPay(c.Request.Context(), &paymentv1.MockPayRequest{
		OrderId:  req.OrderID,
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	if !resp.GetOk() {
		httpx.Fail(c, errcode.Conflict, resp.GetReason())
		return
	}
	httpx.OK(c, gin.H{"ok": true, "status": resp.GetStatus()})
}

// GetOrder 查询订单。
func (h *Handlers) GetOrder(c *gin.Context) {
	resp, err := h.Payment.GetOrder(c.Request.Context(), &paymentv1.GetOrderRequest{
		OrderId:  c.Param("id"),
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, orderJSON(resp))
}
