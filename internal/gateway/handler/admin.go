package handler

import (
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	mailv1 "ngame/api/gen/go/mail/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

type createGlobalMailReq struct {
	Title        string `json:"title" binding:"required"`
	Content      string `json:"content"`
	RewardJSON   string `json:"reward_json"`
	StartAt      int64  `json:"start_at"`
	ExpireAt     int64  `json:"expire_at"`
	TargetRegion string `json:"target_region"`
}

// CreateGlobalMail 管理端创建全服邮件，并记录结构化审计日志（不打印 token 明文）。
func (h *Handlers) CreateGlobalMail(c *gin.Context) {
	var req createGlobalMailReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Mail.CreateGlobalMail(c.Request.Context(), &mailv1.CreateGlobalMailRequest{
		Title:        req.Title,
		Content:      req.Content,
		RewardJson:   req.RewardJSON,
		StartAt:      req.StartAt,
		ExpireAt:     req.ExpireAt,
		TargetRegion: req.TargetRegion,
	})
	if err != nil {
		h.recordAudit(c, "create_global_mail", "global_mail", 0, map[string]any{
			"title": req.Title, "target_region": req.TargetRegion,
		}, err)
		fail(c, err)
		return
	}
	auditLog(c, h.Logger, "create_global_mail",
		zap.Int64("global_mail_id", resp.GetId()),
		zap.String("title", req.Title),
		zap.String("target_region", req.TargetRegion),
		zap.Int64("start_at", req.StartAt),
		zap.Int64("expire_at", req.ExpireAt))
	h.recordAudit(c, "create_global_mail", "global_mail", resp.GetId(), map[string]any{
		"title": req.Title, "content": req.Content, "reward_json": req.RewardJSON,
		"start_at": req.StartAt, "expire_at": req.ExpireAt, "target_region": req.TargetRegion,
	}, nil)
	httpx.OK(c, gin.H{"id": resp.GetId()})
}

type createAnnouncementReq struct {
	Title     string `json:"title" binding:"required"`
	Content   string `json:"content"`
	StartAt   int64  `json:"start_at"`
	EndAt     int64  `json:"end_at"`
	Pinned    bool   `json:"pinned"`
	Channel   string `json:"channel"`
	SortOrder int32  `json:"sort_order"`
}

// CreateAnnouncement 管理端创建公告，并记录结构化审计日志。
func (h *Handlers) CreateAnnouncement(c *gin.Context) {
	var req createAnnouncementReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Mail.CreateAnnouncement(c.Request.Context(), &mailv1.CreateAnnouncementRequest{
		Title:     req.Title,
		Content:   req.Content,
		StartAt:   req.StartAt,
		EndAt:     req.EndAt,
		Pinned:    req.Pinned,
		Channel:   req.Channel,
		SortOrder: req.SortOrder,
	})
	if err != nil {
		h.recordAudit(c, "create_announcement", "announcement", 0, map[string]any{
			"title": req.Title, "channel": req.Channel,
		}, err)
		fail(c, err)
		return
	}
	auditLog(c, h.Logger, "create_announcement",
		zap.Int64("announcement_id", resp.GetId()),
		zap.String("title", req.Title),
		zap.String("channel", req.Channel),
		zap.Int64("start_at", req.StartAt),
		zap.Int64("end_at", req.EndAt),
		zap.Bool("pinned", req.Pinned))
	h.recordAudit(c, "create_announcement", "announcement", resp.GetId(), map[string]any{
		"title": req.Title, "content": req.Content, "start_at": req.StartAt,
		"end_at": req.EndAt, "pinned": req.Pinned, "channel": req.Channel, "sort_order": req.SortOrder,
	}, nil)
	httpx.OK(c, gin.H{"id": resp.GetId()})
}

// auditLog 统一输出管理端写操作审计字段：动作、目标、客户端 IP 与请求 ID。
func auditLog(c *gin.Context, logger *zap.Logger, action string, fields ...zap.Field) {
	if logger == nil {
		return
	}
	base := []zap.Field{
		zap.String("audit_action", action),
		zap.String("admin_auth", "admin_token"),
		zap.String("client_ip", c.ClientIP()),
		zap.String("request_id", c.GetString(httpx.ContextRequestID)),
	}
	logger.Info("admin audit", append(base, fields...)...)
}
