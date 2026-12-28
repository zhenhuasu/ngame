package handler

import (
	"strings"

	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListAdminConfigs 分页列出当前生效配置，可按 config_type 过滤。
func (h *Handlers) ListAdminConfigs(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	offset, err := parseOptionalInt32(c.Query("offset"), 0)
	if err != nil || offset < 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid offset")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListConfigs(c.Request.Context(), &adminv1.AdminListConfigsRequest{
		ConfigType: c.Query("config_type"), Limit: limit, Offset: offset, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, adminConfigEntryJSON(e))
	}
	httpx.OK(c, gin.H{"entries": entries})
}

// GetAdminConfig 查询单个配置项的当前生效内容。
func (h *Handlers) GetAdminConfig(c *gin.Context) {
	configType := strings.TrimSpace(c.Param("config_type"))
	configKey := strings.TrimSpace(c.Param("config_key"))
	if configType == "" || configKey == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid config type or key")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.GetConfig(c.Request.Context(), &adminv1.AdminGetConfigRequest{
		ConfigType: configType, ConfigKey: configKey, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminConfigEntryJSON(resp))
}

// ListAdminConfigVersions 分页查询配置历史版本快照。
func (h *Handlers) ListAdminConfigVersions(c *gin.Context) {
	configType := strings.TrimSpace(c.Param("config_type"))
	configKey := strings.TrimSpace(c.Param("config_key"))
	if configType == "" || configKey == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid config type or key")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	beforeVersion, err := parseOptionalInt32(c.Query("before_version"), 0)
	if err != nil || beforeVersion < 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid before_version")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListConfigVersions(c.Request.Context(), &adminv1.AdminListConfigVersionsRequest{
		ConfigType: configType, ConfigKey: configKey,
		Limit: limit, BeforeVersion: beforeVersion, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	entries := make([]gin.H, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, adminConfigEntryJSON(e))
	}
	httpx.OK(c, gin.H{"entries": entries})
}

type adminPublishConfigReq struct {
	ConfigJSON      string `json:"config_json" binding:"required"`
	ExpectedVersion int32  `json:"expected_version"`
	Reason          string `json:"reason"`
	ApprovalID      string `json:"approval_id"`
}

// PublishAdminConfig 发布配置新版本；未携带已批准 approval_id 时仅创建待审批单。
func (h *Handlers) PublishAdminConfig(c *gin.Context) {
	configType := strings.TrimSpace(c.Param("config_type"))
	configKey := strings.TrimSpace(c.Param("config_key"))
	if configType == "" || configKey == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid config type or key")
		return
	}
	var req adminPublishConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.PublishConfig(c.Request.Context(), &adminv1.AdminPublishConfigRequest{
		ConfigType: configType, ConfigKey: configKey, ConfigJson: req.ConfigJSON,
		ExpectedVersion: req.ExpectedVersion, Reason: req.Reason,
		ApprovalId: req.ApprovalID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminConfigResultJSON(resp))
}

type adminRollbackConfigReq struct {
	TargetVersion   int32  `json:"target_version" binding:"required"`
	ExpectedVersion int32  `json:"expected_version"`
	Reason          string `json:"reason"`
	ApprovalID      string `json:"approval_id"`
}

// RollbackAdminConfig 将历史版本复制为新版本发布；未携带已批准 approval_id 时仅创建待审批单。
func (h *Handlers) RollbackAdminConfig(c *gin.Context) {
	configType := strings.TrimSpace(c.Param("config_type"))
	configKey := strings.TrimSpace(c.Param("config_key"))
	if configType == "" || configKey == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid config type or key")
		return
	}
	var req adminRollbackConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.RollbackConfig(c.Request.Context(), &adminv1.AdminRollbackConfigRequest{
		ConfigType: configType, ConfigKey: configKey,
		TargetVersion: req.TargetVersion, ExpectedVersion: req.ExpectedVersion,
		Reason: req.Reason, ApprovalId: req.ApprovalID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminConfigResultJSON(resp))
}
