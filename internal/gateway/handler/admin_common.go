package handler

import (
	"errors"
	"io"
	"strings"

	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
)

// AdminBearerToken 从管理端请求头提取会话 token。
//
// 优先读取 Authorization: Bearer <token>，同时兼容 X-Admin-Session 头方便脚本调用；
// 静态 X-Admin-Token 不作为会话 token 使用，由独立 break-glass 分支处理。
func AdminBearerToken(c *gin.Context) string {
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(header) > 7 && strings.EqualFold(header[:7], "Bearer ") {
		if token := strings.TrimSpace(header[7:]); token != "" {
			return token
		}
	}
	return strings.TrimSpace(c.GetHeader("X-Admin-Session"))
}

// bindOptionalJSON 绑定可为空的 JSON 请求体；空 body 视为零值请求。
//
// 审批备注等接口允许不传 body，这里把 io.EOF 归一化为成功，避免客户端必须发送 {}。
func bindOptionalJSON(c *gin.Context, dst any) error {
	if c.Request == nil || c.Request.Body == nil {
		return nil
	}
	if err := c.ShouldBindJSON(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// adminStringsJSON 保证字符串数组序列化为 [] 而非 null，避免前端遍历异常。
func adminStringsJSON(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

// adminProfileJSON 将管理员资料 proto 转换为对外 JSON。
func adminProfileJSON(p *adminv1.AdminProfile) gin.H {
	if p == nil {
		return nil
	}
	return gin.H{
		"id":           p.GetId(),
		"username":     p.GetUsername(),
		"display_name": p.GetDisplayName(),
		"status":       p.GetStatus(),
		"roles":        adminStringsJSON(p.GetRoles()),
		"permissions":  adminStringsJSON(p.GetPermissions()),
		"expires_at":   p.GetExpiresAt(),
	}
}

// adminApprovalJSON 将审批单转换为对外 JSON。
func adminApprovalJSON(a *adminv1.ApprovalInfo) gin.H {
	if a == nil {
		return nil
	}
	return gin.H{
		"id":               a.GetId(),
		"approval_id":      a.GetApprovalId(),
		"action":           a.GetAction(),
		"target_type":      a.GetTargetType(),
		"target_id":        a.GetTargetId(),
		"biz_id":           a.GetBizId(),
		"payload_json":     a.GetPayloadJson(),
		"requested_by":     a.GetRequestedBy(),
		"requested_by_id":  a.GetRequestedById(),
		"status":           a.GetStatus(),
		"approver":         a.GetApprover(),
		"approver_id":      a.GetApproverId(),
		"approval_comment": a.GetApprovalComment(),
		"expires_at":       a.GetExpiresAt(),
		"executed_at":      a.GetExecutedAt(),
		"error_message":    a.GetErrorMessage(),
		"created_at":       a.GetCreatedAt(),
		"updated_at":       a.GetUpdatedAt(),
	}
}

// adminShopOrderJSON 转换商店订单 JSON。
func adminShopOrderJSON(o *adminv1.ShopOrderInfo) gin.H {
	if o == nil {
		return nil
	}
	return gin.H{
		"order_id":    o.GetOrderId(),
		"biz_id":      o.GetBizId(),
		"product_id":  o.GetProductId(),
		"currency":    o.GetCurrency(),
		"price":       o.GetPrice(),
		"reward_json": o.GetRewardJson(),
		"status":      o.GetStatus(),
		"reason":      o.GetReason(),
		"retry_count": o.GetRetryCount(),
		"created_at":  o.GetCreatedAt(),
		"updated_at":  o.GetUpdatedAt(),
	}
}

// adminPaymentOrderJSON 转换充值订单 JSON。
func adminPaymentOrderJSON(o *adminv1.PaymentOrderInfo) gin.H {
	if o == nil {
		return nil
	}
	return gin.H{
		"order_id":   o.GetOrderId(),
		"product_id": o.GetProductId(),
		"amount":     o.GetAmount(),
		"gold":       o.GetGold(),
		"item_id":    o.GetItemId(),
		"item_count": o.GetItemCount(),
		"status":     o.GetStatus(),
		"channel":    o.GetChannel(),
		"paid_at":    o.GetPaidAt(),
		"created_at": o.GetCreatedAt(),
		"updated_at": o.GetUpdatedAt(),
	}
}

// adminShopRefundResultJSON 转换商店退款结果 JSON。
func adminShopRefundResultJSON(r *adminv1.AdminShopRefundResult) gin.H {
	if r == nil {
		return nil
	}
	return gin.H{
		"ok":                   r.GetOk(),
		"duplicate":            r.GetDuplicate(),
		"approval_required":    r.GetApprovalRequired(),
		"approval_id":          r.GetApprovalId(),
		"refund_id":            r.GetRefundId(),
		"order_id":             r.GetOrderId(),
		"biz_id":               r.GetBizId(),
		"status":               r.GetStatus(),
		"amount":               r.GetAmount(),
		"currency":             r.GetCurrency(),
		"reason":               r.GetReason(),
		"reward_recovery_json": r.GetRewardRecoveryJson(),
		"cost_json":            r.GetCostJson(),
		"order":                adminShopOrderJSON(r.GetOrder()),
	}
}

// adminPaymentRefundResultJSON 转换充值退款结果 JSON。
func adminPaymentRefundResultJSON(r *adminv1.AdminPaymentRefundResult) gin.H {
	if r == nil {
		return nil
	}
	return gin.H{
		"ok":                 r.GetOk(),
		"duplicate":          r.GetDuplicate(),
		"approval_required":  r.GetApprovalRequired(),
		"approval_id":        r.GetApprovalId(),
		"refund_id":          r.GetRefundId(),
		"order_id":           r.GetOrderId(),
		"biz_id":             r.GetBizId(),
		"status":             r.GetStatus(),
		"amount":             r.GetAmount(),
		"reason":             r.GetReason(),
		"wallet_refunded":    r.GetWalletRefunded(),
		"channel_refunded":   r.GetChannelRefunded(),
		"channel_refund_id":  r.GetChannelRefundId(),
		"item_recovery_json": r.GetItemRecoveryJson(),
		"error_message":      r.GetErrorMessage(),
		"order":              adminPaymentOrderJSON(r.GetOrder()),
	}
}

// adminConfigEntryJSON 转换配置条目 JSON。
func adminConfigEntryJSON(e *adminv1.AdminConfigEntry) gin.H {
	if e == nil {
		return nil
	}
	return gin.H{
		"config_type": e.GetConfigType(),
		"config_key":  e.GetConfigKey(),
		"version":     e.GetVersion(),
		"config_json": e.GetConfigJson(),
		"updated_at":  e.GetUpdatedAt(),
	}
}

// adminConfigResultJSON 转换配置发布/回滚结果 JSON。
func adminConfigResultJSON(r *adminv1.AdminConfigPublishResult) gin.H {
	if r == nil {
		return nil
	}
	out := gin.H{
		"ok":                r.GetOk(),
		"approval_required": r.GetApprovalRequired(),
		"approval_id":       r.GetApprovalId(),
	}
	if e := r.GetEntry(); e != nil {
		out["entry"] = adminConfigEntryJSON(e)
	}
	return out
}

// adminRefundRecordJSON 转换通用退款单 JSON。
func adminRefundRecordJSON(r *adminv1.AdminRefundRecord) gin.H {
	if r == nil {
		return nil
	}
	return gin.H{
		"refund_id":             r.GetRefundId(),
		"order_type":            r.GetOrderType(),
		"order_id":              r.GetOrderId(),
		"player_id":             r.GetPlayerId(),
		"biz_id":                r.GetBizId(),
		"amount":                r.GetAmount(),
		"currency":              r.GetCurrency(),
		"status":                r.GetStatus(),
		"previous_order_status": r.GetPreviousOrderStatus(),
		"reason":                r.GetReason(),
		"operator":              r.GetOperator(),
		"approval_id":           r.GetApprovalId(),
		"wallet_refunded":       r.GetWalletRefunded(),
		"channel_refunded":      r.GetChannelRefunded(),
		"channel_refund_id":     r.GetChannelRefundId(),
		"reward_recovery_json":  r.GetRewardRecoveryJson(),
		"cost_json":             r.GetCostJson(),
		"item_recovery_json":    r.GetItemRecoveryJson(),
		"error_message":         r.GetErrorMessage(),
		"created_at":            r.GetCreatedAt(),
		"updated_at":            r.GetUpdatedAt(),
	}
}
