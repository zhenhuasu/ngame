package handler

import (
	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListAdminAdmins 返回管理员账号列表（含角色与权限点）。
func (h *Handlers) ListAdminAdmins(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListAdmins(c.Request.Context(), &adminv1.ListAdminsRequest{
		Limit: limit, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	admins := make([]gin.H, 0, len(resp.GetAdmins()))
	for _, a := range resp.GetAdmins() {
		admins = append(admins, adminProfileJSON(a))
	}
	httpx.OK(c, gin.H{"admins": admins})
}

type adminCreateReq struct {
	Username    string   `json:"username" binding:"required"`
	Password    string   `json:"password" binding:"required"`
	DisplayName string   `json:"display_name"`
	Roles       []string `json:"roles" binding:"required"`
}

// CreateAdmin 创建管理员账号并绑定角色；密码只透传给 admin 服务，不写日志与审计参数。
func (h *Handlers) CreateAdmin(c *gin.Context) {
	var req adminCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	profile, err := h.Admin.CreateAdmin(c.Request.Context(), &adminv1.CreateAdminRequest{
		Username: req.Username, Password: req.Password, DisplayName: req.DisplayName,
		Roles: req.Roles, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminProfileJSON(profile))
}

type adminStatusReq struct {
	Status string `json:"status" binding:"required"`
}

// SetAdminStatus 启用/禁用管理员账号；禁用后其全部会话立即失效。
func (h *Handlers) SetAdminStatus(c *gin.Context) {
	adminID, ok := parsePositiveIDParam(c, "admin_id")
	if !ok {
		return
	}
	var req adminStatusReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	profile, err := h.Admin.SetAdminStatus(c.Request.Context(), &adminv1.SetAdminStatusRequest{
		AdminId: adminID, Status: req.Status, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminProfileJSON(profile))
}

type adminRolesReq struct {
	Roles []string `json:"roles" binding:"required"`
}

// SetAdminRoles 覆盖管理员角色集合，并强制该管理员重新登录刷新权限。
func (h *Handlers) SetAdminRoles(c *gin.Context) {
	adminID, ok := parsePositiveIDParam(c, "admin_id")
	if !ok {
		return
	}
	var req adminRolesReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	profile, err := h.Admin.SetAdminRoles(c.Request.Context(), &adminv1.SetAdminRolesRequest{
		AdminId: adminID, Roles: req.Roles, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminProfileJSON(profile))
}

type adminResetPasswordReq struct {
	Password string `json:"password" binding:"required"`
}

// ResetAdminPassword 重置管理员密码并撤销其全部会话。
func (h *Handlers) ResetAdminPassword(c *gin.Context) {
	adminID, ok := parsePositiveIDParam(c, "admin_id")
	if !ok {
		return
	}
	var req adminResetPasswordReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ResetAdminPassword(c.Request.Context(), &adminv1.ResetAdminPasswordRequest{
		AdminId: adminID, Password: req.Password, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": resp.GetOk()})
}

// ListAdminRoles 返回内置角色及权限点定义。
func (h *Handlers) ListAdminRoles(c *gin.Context) {
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListAdminRoles(c.Request.Context(), &adminv1.ListAdminRolesRequest{
		Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	roles := make([]gin.H, 0, len(resp.GetRoles()))
	for _, r := range resp.GetRoles() {
		roles = append(roles, gin.H{
			"code": r.GetCode(), "name": r.GetName(),
			"description": r.GetDescription(), "permissions": adminStringsJSON(r.GetPermissions()),
		})
	}
	httpx.OK(c, gin.H{"roles": roles})
}
