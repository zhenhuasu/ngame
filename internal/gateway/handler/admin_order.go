package handler

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// queryPlayerID 从 query 或请求体读取正整数 player_id，兼容 GET/DELETE 与 POST 两种调用方式。
func queryPlayerID(c *gin.Context, bodyPlayerID int64) (int64, error) {
	raw := strings.TrimSpace(c.Query("player_id"))
	if raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			return 0, errcode.New(errcode.InvalidArgument, "invalid player_id")
		}
		return v, nil
	}
	if bodyPlayerID > 0 {
		return bodyPlayerID, nil
	}
	return 0, errcode.New(errcode.InvalidArgument, "player_id required")
}

// GetAdminShopOrder 管理端查询商店订单详情。
func (h *Handlers) GetAdminShopOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	playerID, err := queryPlayerID(c, 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.GetShopOrder(c.Request.Context(), &adminv1.AdminGetShopOrderRequest{
		PlayerId: playerID, OrderId: orderID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminShopOrderJSON(resp))
}

type adminCloseShopOrderReq struct {
	PlayerID int64  `json:"player_id"`
	Reason   string `json:"reason" binding:"required"`
}

// CloseAdminShopOrder 关闭未扣款商店订单并归还限购额度。
func (h *Handlers) CloseAdminShopOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	var req adminCloseShopOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	playerID, err := queryPlayerID(c, req.PlayerID)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.CloseShopOrder(c.Request.Context(), &adminv1.AdminCloseShopOrderRequest{
		PlayerId: playerID, OrderId: orderID, Reason: req.Reason, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"ok": resp.GetOk(), "duplicate": resp.GetDuplicate(),
		"reason": resp.GetReason(), "order": adminShopOrderJSON(resp.GetOrder()),
	})
}

type adminRefundShopOrderReq struct {
	PlayerID   int64  `json:"player_id"`
	BizID      string `json:"biz_id" binding:"required"`
	Reason     string `json:"reason" binding:"required"`
	ApprovalID string `json:"approval_id"`
}

// RefundAdminShopOrder 为已扣款/已发货商店订单发起整单退款；默认返回待审批单号。
func (h *Handlers) RefundAdminShopOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	var req adminRefundShopOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	playerID, err := queryPlayerID(c, req.PlayerID)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.RefundShopOrder(c.Request.Context(), &adminv1.AdminRefundShopOrderRequest{
		PlayerId: playerID, OrderId: orderID, BizId: req.BizID,
		Reason: req.Reason, ApprovalId: req.ApprovalID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminShopRefundResultJSON(resp))
}

// GetAdminPaymentOrder 管理端按订单号查询充值订单详情。
func (h *Handlers) GetAdminPaymentOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.GetPaymentOrder(c.Request.Context(), &adminv1.AdminGetPaymentOrderRequest{
		OrderId: orderID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminPaymentOrderJSON(resp))
}

type adminClosePaymentOrderReq struct {
	Reason string `json:"reason" binding:"required"`
}

// CloseAdminPaymentOrder 关闭未支付充值订单；渠道不支持关单时由 admin 服务返回冲突/前置条件错误。
func (h *Handlers) CloseAdminPaymentOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	var req adminClosePaymentOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ClosePaymentOrder(c.Request.Context(), &adminv1.AdminClosePaymentOrderRequest{
		OrderId: orderID, Reason: req.Reason, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"ok": resp.GetOk(), "duplicate": resp.GetDuplicate(),
		"reason": resp.GetReason(), "order": adminPaymentOrderJSON(resp.GetOrder()),
	})
}

type adminRefundPaymentOrderReq struct {
	BizID      string `json:"biz_id" binding:"required"`
	Reason     string `json:"reason" binding:"required"`
	ApprovalID string `json:"approval_id"`
}

// RefundAdminPaymentOrder 为已支付充值订单发起整单退款；默认返回待审批单号。
func (h *Handlers) RefundAdminPaymentOrder(c *gin.Context) {
	orderID := strings.TrimSpace(c.Param("order_id"))
	if orderID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid order_id")
		return
	}
	var req adminRefundPaymentOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.RefundPaymentOrder(c.Request.Context(), &adminv1.AdminRefundPaymentOrderRequest{
		OrderId: orderID, BizId: req.BizID, Reason: req.Reason,
		ApprovalId: req.ApprovalID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminPaymentRefundResultJSON(resp))
}

// ListAdminRefunds 分页查询商店/充值退款单。
func (h *Handlers) ListAdminRefunds(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	offset64, err := parseOptionalInt64(c.Query("offset"))
	if err != nil || offset64 < 0 || offset64 > int64(^uint32(0)>>1) {
		httpx.Fail(c, errcode.InvalidArgument, "invalid offset")
		return
	}
	playerID, err := parseOptionalInt64(c.Query("player_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid player_id")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListRefunds(c.Request.Context(), &adminv1.AdminListRefundsRequest{
		OrderType: c.Query("order_type"),
		PlayerId:  playerID,
		OrderId:   c.Query("order_id"),
		Status:    c.Query("status"),
		Limit:     limit,
		Offset:    int32(offset64),
		Audit:     adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	refunds := make([]gin.H, 0, len(resp.GetRefunds()))
	for _, r := range resp.GetRefunds() {
		refunds = append(refunds, adminRefundRecordJSON(r))
	}
	httpx.OK(c, gin.H{"refunds": refunds, "total": resp.GetTotal()})
}
