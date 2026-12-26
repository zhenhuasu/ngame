package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	mailv1 "ngame/api/gen/go/mail/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListMails 查询当前玩家的邮件列表（个人邮件与有效全服邮件合并）。
func (h *Handlers) ListMails(c *gin.Context) {
	resp, err := h.Mail.ListMails(c.Request.Context(), &mailv1.ListMailsRequest{
		PlayerId: httpx.PlayerID(c),
		Region:   httpx.Region(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	mails := make([]gin.H, 0, len(resp.GetMails()))
	for _, m := range resp.GetMails() {
		items := make([]gin.H, 0, len(m.GetItems()))
		for _, it := range m.GetItems() {
			items = append(items, gin.H{"item_id": it.GetItemId(), "count": it.GetCount()})
		}
		mails = append(mails, gin.H{
			"id":         m.GetId(),
			"title":      m.GetTitle(),
			"content":    m.GetContent(),
			"gold":       m.GetGold(),
			"diamond":    m.GetDiamond(),
			"exp":        m.GetExp(),
			"item_id":    m.GetItemId(),
			"item_count": m.GetItemCount(),
			"items":      items,
			"expire_at":  m.GetExpireAt(),
			"read":       m.GetRead(),
			"claimed":    m.GetClaimed(),
			"created_at": m.GetCreatedAt(),
			"is_global":  m.GetIsGlobal(),
		})
	}
	httpx.OK(c, gin.H{"mails": mails})
}

func parseID(c *gin.Context, name string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(name), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid "+name)
		return 0, false
	}
	return id, true
}

// ReadMail 标记邮件已读（个人邮件或全服邮件）。
func (h *Handlers) ReadMail(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if _, err := h.Mail.ReadMail(c.Request.Context(), &mailv1.ReadMailRequest{
		PlayerId: httpx.PlayerID(c),
		MailId:   id,
		Region:   httpx.Region(c),
	}); err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": true})
}

// ClaimMail 领取邮件附件（个人邮件或全服邮件）。
func (h *Handlers) ClaimMail(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	resp, err := h.Mail.ClaimMail(c.Request.Context(), &mailv1.ClaimMailRequest{
		PlayerId: httpx.PlayerID(c),
		MailId:   id,
		Region:   httpx.Region(c),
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
		"ok":         true,
		"gold":       resp.GetGold(),
		"diamond":    resp.GetDiamond(),
		"exp":        resp.GetExp(),
		"item_id":    resp.GetItemId(),
		"item_count": resp.GetItemCount(),
		"items":      items,
	})
}

// ListAnnouncements 公开查询当前生效公告，可按渠道过滤。
func (h *Handlers) ListAnnouncements(c *gin.Context) {
	resp, err := h.Mail.ListAnnouncements(c.Request.Context(), &mailv1.ListAnnouncementsRequest{
		Channel: c.Query("channel"),
	})
	if err != nil {
		fail(c, err)
		return
	}
	list := make([]gin.H, 0, len(resp.GetAnnouncements()))
	for _, a := range resp.GetAnnouncements() {
		list = append(list, gin.H{
			"id":         a.GetId(),
			"title":      a.GetTitle(),
			"content":    a.GetContent(),
			"start_at":   a.GetStartAt(),
			"end_at":     a.GetEndAt(),
			"pinned":     a.GetPinned(),
			"channel":    a.GetChannel(),
			"sort_order": a.GetSortOrder(),
			"created_at": a.GetCreatedAt(),
		})
	}
	httpx.OK(c, gin.H{"announcements": list})
}
