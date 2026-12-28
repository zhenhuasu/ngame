package handler

import (
	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

type adminLoginReq struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// AdminLogin 管理员账号密码登录并签发会话 token；token 仅在此响应返回一次。
func (h *Handlers) AdminLogin(c *gin.Context) {
	var req adminLoginReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.AdminLogin(c.Request.Context(), &adminv1.AdminLoginRequest{
		Username: req.Username,
		Password: req.Password,
		ClientIp: c.ClientIP(),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"token":      resp.GetToken(),
		"expires_at": resp.GetExpiresAt(),
		"profile":    adminProfileJSON(resp.GetProfile()),
	})
}

// AdminLogout 撤销当前管理员会话；静态 break-glass token 无会话可撤销，直接幂等返回成功。
func (h *Handlers) AdminLogout(c *gin.Context) {
	if httpx.IsAdminStatic(c) {
		httpx.OK(c, gin.H{"ok": true})
		return
	}
	token := AdminBearerToken(c)
	if token == "" {
		httpx.Fail(c, errcode.Unauthorized, "admin session required")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.AdminLogout(c.Request.Context(), &adminv1.AdminLogoutRequest{
		Token: token,
		Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": resp.GetOk()})
}

// GetAdminMe 返回当前管理员资料、角色与权限集合。
func (h *Handlers) GetAdminMe(c *gin.Context) {
	if httpx.IsAdminStatic(c) {
		// 静态 break-glass token 没有数据库账号，返回合成超级管理员资料用于前端展示。
		httpx.OK(c, adminProfileJSON(&adminv1.AdminProfile{
			Id: 0, Username: adminOperatorStatic, DisplayName: adminOperatorStatic,
			Status: "active", Roles: []string{"super_admin"}, Permissions: []string{"*"},
		}))
		return
	}
	token := AdminBearerToken(c)
	if token == "" {
		httpx.Fail(c, errcode.Unauthorized, "admin session required")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	profile, err := h.Admin.GetAdminMe(c.Request.Context(), &adminv1.GetAdminMeRequest{Token: token})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminProfileJSON(profile))
}
