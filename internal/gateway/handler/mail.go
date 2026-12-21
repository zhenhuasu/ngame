package handler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	mailv1 "ngame/api/gen/go/mail/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListMails 查询当前玩家的邮件列表。
func (h *Handlers) ListMails(c *gin.Context) {
	resp, err := h.Mail.ListMails(c.Request.Context(), &mailv1.ListMailsRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	mails := make([]gin.H, 0, len(resp.GetMails()))
	for _, m := range resp.GetMails() {
		mails = append(mails, gin.H{
			"id":         m.GetId(),
			"title":      m.GetTitle(),
			"content":    m.GetContent(),
			"gold":       m.GetGold(),
			"diamond":    m.GetDiamond(),
			"item_id":    m.GetItemId(),
			"item_count": m.GetItemCount(),
			"expire_at":  m.GetExpireAt(),
			"read":       m.GetRead(),
			"claimed":    m.GetClaimed(),
			"created_at": m.GetCreatedAt(),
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

// ReadMail 标记邮件已读。
func (h *Handlers) ReadMail(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if _, err := h.Mail.ReadMail(c.Request.Context(), &mailv1.ReadMailRequest{
		PlayerId: httpx.PlayerID(c),
		MailId:   id,
	}); err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": true})
}

// ClaimMail 领取邮件附件。
func (h *Handlers) ClaimMail(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	resp, err := h.Mail.ClaimMail(c.Request.Context(), &mailv1.ClaimMailRequest{
		PlayerId: httpx.PlayerID(c),
		MailId:   id,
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
		"gold":       resp.GetGold(),
		"diamond":    resp.GetDiamond(),
		"item_id":    resp.GetItemId(),
		"item_count": resp.GetItemCount(),
	})
}
