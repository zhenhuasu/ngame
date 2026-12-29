package handler

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

const (
	// adminAuditWriteTimeout 限制网关补写审计的等待时间，避免 admin 服务慢响应拖住 GM 请求返回。
	adminAuditWriteTimeout = 2 * time.Second
	// adminOperatorStatic 是静态 X-Admin-Token 鉴权下的统一操作人标识，与 admin 服务默认值一致。
	adminOperatorStatic = "admin_token"
)

// GetAdminPlayerOverview 管理端查询玩家聚合总览（资料/进度/资产/邮件/订单/风控）。
//
// 列表条数由 query limit 控制，缺省与上限由 admin 服务统一规范化。
func (h *Handlers) GetAdminPlayerOverview(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.GetPlayerOverview(c.Request.Context(), &adminv1.GetPlayerOverviewRequest{
		PlayerId: playerID,
		Limit:    limit,
		Audit:    adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, playerOverviewJSON(resp))
}

type adminGrantRewardReq struct {
	BizID      string `json:"biz_id"`
	ApprovalID string `json:"approval_id"`
	Gold       int64  `json:"gold"`
	Diamond    int64  `json:"diamond"`
	Exp        int64  `json:"exp"`
	Items      []struct {
		ItemID int32 `json:"item_id"`
		Count  int64 `json:"count"`
	} `json:"items"`
}

// GrantAdminReward 管理端向玩家发放奖励；biz_id 由调用方提供并强制非空以支持安全重试。
func (h *Handlers) GrantAdminReward(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	var req adminGrantRewardReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	items := make([]*adminv1.RewardItem, 0, len(req.Items))
	for _, it := range req.Items {
		items = append(items, &adminv1.RewardItem{ItemId: it.ItemID, Count: it.Count})
	}
	resp, err := h.Admin.GrantReward(c.Request.Context(), &adminv1.GrantRewardRequest{
		PlayerId:   playerID,
		Gold:       req.Gold,
		Diamond:    req.Diamond,
		Exp:        req.Exp,
		Items:      items,
		BizId:      req.BizID,
		ApprovalId: req.ApprovalID,
		Audit:      adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	outItems := make([]gin.H, 0, len(resp.GetItems()))
	for _, it := range resp.GetItems() {
		outItems = append(outItems, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
	}
	httpx.OK(c, gin.H{
		"ok":                resp.GetOk(),
		"biz_id":            resp.GetBizId(),
		"gold":              resp.GetGold(),
		"diamond":           resp.GetDiamond(),
		"exp":               resp.GetExp(),
		"items":             outItems,
		"approval_required": resp.GetApprovalRequired(),
		"approval_id":       resp.GetApprovalId(),
	})
}

type adminSendMailReq struct {
	BizID      string `json:"biz_id"`
	ApprovalID string `json:"approval_id"`
	Title      string `json:"title"`
	Content    string `json:"content"`
	Gold       int64  `json:"gold"`
	Diamond    int64  `json:"diamond"`
	ItemID     int32  `json:"item_id"`
	ItemCount  int64  `json:"item_count"`
	ExpireAt   int64  `json:"expire_at"`
}

// SendAdminMail 管理端向指定玩家发送个人邮件；biz_id 强制非空保证重试不重复发件。
func (h *Handlers) SendAdminMail(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	var req adminSendMailReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.SendMail(c.Request.Context(), &adminv1.SendPlayerMailRequest{
		PlayerId:   playerID,
		Title:      req.Title,
		Content:    req.Content,
		Gold:       req.Gold,
		Diamond:    req.Diamond,
		ItemId:     req.ItemID,
		ItemCount:  req.ItemCount,
		ExpireAt:   req.ExpireAt,
		BizId:      req.BizID,
		ApprovalId: req.ApprovalID,
		Audit:      adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"mail_id":           resp.GetMailId(),
		"biz_id":            resp.GetBizId(),
		"approval_required": resp.GetApprovalRequired(),
		"approval_id":       resp.GetApprovalId(),
	})
}

// BanAdminPlayer 管理端封禁账号；旧 token 会因 session_version 递增立即失效。
func (h *Handlers) BanAdminPlayer(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.BanAccount(c.Request.Context(), &adminv1.BanAccountRequest{
		PlayerId: playerID,
		Audit:    adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, accountControlJSON(resp))
}

// UnbanAdminPlayer 管理端解封账号；解封后需重新登录获取新会话版本 token。
func (h *Handlers) UnbanAdminPlayer(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.UnbanAccount(c.Request.Context(), &adminv1.UnbanAccountRequest{
		PlayerId: playerID,
		Audit:    adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, accountControlJSON(resp))
}

// KickAdminPlayer 管理端踢玩家下线，等价于让当前会话版本失效。
func (h *Handlers) KickAdminPlayer(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.KickAccount(c.Request.Context(), &adminv1.KickAccountRequest{
		PlayerId: playerID,
		Audit:    adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, accountControlJSON(resp))
}

type adminMuteReq struct {
	DurationSeconds int64 `json:"duration_seconds"`
}

// MuteAdminPlayer 管理端设置/解除禁言；duration_seconds=0 表示解除禁言。
func (h *Handlers) MuteAdminPlayer(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	var req adminMuteReq
	// 允许空 body 等价于解除禁言，便于运维直接调用；其余字段缺失按 0 处理由 admin 服务校验。
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			httpx.Fail(c, errcode.InvalidArgument, err.Error())
			return
		}
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.MuteAccount(c.Request.Context(), &adminv1.MuteAccountRequest{
		PlayerId:        playerID,
		DurationSeconds: req.DurationSeconds,
		Audit:           adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, accountControlJSON(resp))
}

// UnlockAdminPlayer 管理端解除账号登录失败锁定；权限与审计由 admin 服务统一二次校验与落库。
func (h *Handlers) UnlockAdminPlayer(c *gin.Context) {
	playerID, ok := parsePositiveIDParam(c, "player_id")
	if !ok {
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.UnlockLogin(c.Request.Context(), &adminv1.UnlockLoginRequest{
		PlayerId: playerID,
		Audit:    adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"ok":         resp.GetOk(),
		"player_id":  resp.GetPlayerId(),
		"username":   resp.GetUsername(),
		"was_locked": resp.GetWasLocked(),
	})
}

// ListAdminAuditLogs 管理端按动作/目标/主键游标倒序查询审计日志。
func (h *Handlers) ListAdminAuditLogs(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	targetID, err := parseOptionalInt64(c.Query("target_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid target_id")
		return
	}
	beforeID, err := parseOptionalInt64(c.Query("before_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid before_id")
		return
	}
	from, err := parseOptionalInt64(c.Query("from"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid from")
		return
	}
	to, err := parseOptionalInt64(c.Query("to"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid to")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListAuditLogs(c.Request.Context(), &adminv1.ListAuditLogsRequest{
		Action:     c.Query("action"),
		TargetType: c.Query("target_type"),
		TargetId:   targetID,
		Limit:      limit,
		BeforeId:   beforeID,
		From:       from,
		To:         to,
		Audit:      adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, gin.H{
			"id":            e.GetId(),
			"action":        e.GetAction(),
			"target_type":   e.GetTargetType(),
			"target_id":     e.GetTargetId(),
			"operator":      e.GetOperator(),
			"params_json":   e.GetParamsJson(),
			"result":        e.GetResult(),
			"error_message": e.GetErrorMessage(),
			"client_ip":     e.GetClientIp(),
			"request_id":    e.GetRequestId(),
			"created_at":    e.GetCreatedAt(),
			"operator_id":   e.GetOperatorId(),
			"approval_id":   e.GetApprovalId(),
		})
	}
	httpx.OK(c, gin.H{
		"entries":        entries,
		"has_more":       resp.GetHasMore(),
		"next_before_id": resp.GetNextBeforeId(),
	})
}

// parsePositiveIDParam 解析路径中的正整数 ID；失败时已写出统一错误响应。
func parsePositiveIDParam(c *gin.Context, name string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(name), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid "+name)
		return 0, false
	}
	return id, true
}

// adminUnavailable 在网关未装配 admin 客户端时返回服务不可用，避免空指针。
func (h *Handlers) adminUnavailable(c *gin.Context) bool {
	if h.Admin != nil {
		return false
	}
	httpx.Fail(c, errcode.Internal, "service unavailable")
	return true
}

// adminAuditMeta 构造透传给 admin 服务的审计上下文；不携带 X-Admin-Token 或会话 token 明文。
//
// 会话管理员由认证中间件写入真实用户名与 ID，静态 X-Admin-Token 保持 admin_token/id=0；
// 直接调用 handler 的单测没有认证上下文时回退 admin_token，保持阶段三批次 A 行为兼容。
func adminAuditMeta(c *gin.Context) *adminv1.AuditMeta {
	operator := httpx.AdminUsername(c)
	if operator == "" {
		operator = adminOperatorStatic
	}
	return &adminv1.AuditMeta{
		Operator:   operator,
		ClientIp:   c.ClientIP(),
		RequestId:  c.GetString(httpx.ContextRequestID),
		OperatorId: httpx.AdminID(c),
	}
}

// recordAudit 将既有管理端写操作补充落库到 admin_audit_log。
//
// 仅在 admin 客户端已装配时执行，避免未部署 admin 服务时影响原有接口；
// 使用脱离请求取消的短超时上下文，业务响应后仍尽量把审计写入落库，失败仅记录告警日志。
func (h *Handlers) recordAudit(c *gin.Context, action, targetType string, targetID int64, params any, opErr error) {
	if h.Admin == nil {
		return
	}
	result := "success"
	errMsg := ""
	if opErr != nil {
		result = "failed"
		errMsg = opErr.Error()
	}
	paramsJSON := "{}"
	if params != nil {
		if raw, err := json.Marshal(params); err == nil {
			paramsJSON = string(raw)
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), adminAuditWriteTimeout)
	defer cancel()
	operator := httpx.AdminUsername(c)
	if operator == "" {
		operator = adminOperatorStatic
	}
	if _, err := h.Admin.RecordAudit(ctx, &adminv1.RecordAuditRequest{
		Action:       action,
		TargetType:   targetType,
		TargetId:     targetID,
		Operator:     operator,
		OperatorId:   httpx.AdminID(c),
		ParamsJson:   paramsJSON,
		Result:       result,
		ErrorMessage: errMsg,
		ClientIp:     c.ClientIP(),
		RequestId:    c.GetString(httpx.ContextRequestID),
	}); err != nil && h.Logger != nil {
		h.Logger.Warn("record admin audit failed",
			zap.String("audit_action", action),
			zap.Error(err))
	}
}

// accountStateJSON 将 proto 账号状态转换为管理端 JSON。
func accountStateJSON(s *adminv1.AccountState) gin.H {
	if s == nil {
		return nil
	}
	return gin.H{
		"player_id":       s.GetPlayerId(),
		"status":          s.GetStatus(),
		"session_version": s.GetSessionVersion(),
		"mute_until":      s.GetMuteUntil(),
		"exists":          s.GetExists(),
	}
}

// accountControlJSON 转换账号控制接口响应。
func accountControlJSON(resp *adminv1.AccountControlReply) gin.H {
	return gin.H{
		"state":   accountStateJSON(resp.GetState()),
		"changed": resp.GetChanged(),
	}
}

// playerOverviewJSON 将玩家总览 proto 转换成对外 JSON；列表字段始终返回数组而非 null。
func playerOverviewJSON(resp *adminv1.PlayerOverviewReply) gin.H {
	out := gin.H{
		"player_id":       resp.GetPlayerId(),
		"account":         accountStateJSON(resp.GetAccount()),
		"gold_balance":    resp.GetGoldBalance(),
		"diamond_balance": resp.GetDiamondBalance(),
	}
	if p := resp.GetProfile(); p != nil {
		out["profile"] = gin.H{
			"player_id":  p.GetPlayerId(),
			"nickname":   p.GetNickname(),
			"avatar":     p.GetAvatar(),
			"level":      p.GetLevel(),
			"exp":        p.GetExp(),
			"gold":       p.GetGold(),
			"diamond":    p.GetDiamond(),
			"created_at": p.GetCreatedAt(),
			"updated_at": p.GetUpdatedAt(),
		}
	} else {
		out["profile"] = nil
	}

	progress := make([]gin.H, 0, len(resp.GetStageProgress()))
	for _, p := range resp.GetStageProgress() {
		progress = append(progress, gin.H{
			"stage_id":   p.GetStageId(),
			"stars":      p.GetStars(),
			"best_ticks": p.GetBestTicks(),
			"updated_at": p.GetUpdatedAt(),
		})
	}
	out["stage_progress"] = progress

	claims := make([]gin.H, 0, len(resp.GetRewardClaims()))
	for _, c := range resp.GetRewardClaims() {
		claims = append(claims, gin.H{
			"id":         c.GetId(),
			"stage_id":   c.GetStageId(),
			"claim_type": c.GetClaimType(),
			"biz_id":     c.GetBizId(),
			"created_at": c.GetCreatedAt(),
		})
	}
	out["reward_claims"] = claims

	items := make([]gin.H, 0, len(resp.GetItems()))
	for _, it := range resp.GetItems() {
		items = append(items, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
	}
	out["items"] = items

	towers := make([]gin.H, 0, len(resp.GetTowers()))
	for _, t := range resp.GetTowers() {
		towers = append(towers, gin.H{"tower_id": t.GetTowerId(), "level": t.GetLevel()})
	}
	out["towers"] = towers

	out["gold_ledger"] = ledgerJSON(resp.GetGoldLedger())
	out["diamond_ledger"] = ledgerJSON(resp.GetDiamondLedger())

	mails := make([]gin.H, 0, len(resp.GetMails()))
	for _, m := range resp.GetMails() {
		mails = append(mails, gin.H{
			"id":         m.GetId(),
			"title":      m.GetTitle(),
			"gold":       m.GetGold(),
			"diamond":    m.GetDiamond(),
			"item_id":    m.GetItemId(),
			"item_count": m.GetItemCount(),
			"expire_at":  m.GetExpireAt(),
			"read":       m.GetRead(),
			"claimed":    m.GetClaimed(),
			"status":     m.GetStatus(),
			"created_at": m.GetCreatedAt(),
			"is_global":  m.GetIsGlobal(),
		})
	}
	out["mails"] = mails

	shopOrders := make([]gin.H, 0, len(resp.GetShopOrders()))
	for _, o := range resp.GetShopOrders() {
		shopOrders = append(shopOrders, gin.H{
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
		})
	}
	out["shop_orders"] = shopOrders

	paymentOrders := make([]gin.H, 0, len(resp.GetPaymentOrders()))
	for _, o := range resp.GetPaymentOrders() {
		paymentOrders = append(paymentOrders, gin.H{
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
		})
	}
	out["payment_orders"] = paymentOrders

	riskEvents := make([]gin.H, 0, len(resp.GetRiskEvents()))
	for _, e := range resp.GetRiskEvents() {
		riskEvents = append(riskEvents, gin.H{
			"id":         e.GetId(),
			"event_type": e.GetEventType(),
			"battle_id":  e.GetBattleId(),
			"severity":   e.GetSeverity(),
			"detail":     e.GetDetail(),
			"created_at": e.GetCreatedAt(),
		})
	}
	out["risk_events"] = riskEvents
	return out
}

// ledgerJSON 转换金币/钻石账本流水。
func ledgerJSON(rows []*adminv1.LedgerEntry) []gin.H {
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{
			"id":            r.GetId(),
			"biz_type":      r.GetBizType(),
			"biz_id":        r.GetBizId(),
			"amount":        r.GetAmount(),
			"balance_after": r.GetBalanceAfter(),
			"created_at":    r.GetCreatedAt(),
		})
	}
	return out
}
