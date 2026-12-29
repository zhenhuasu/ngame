package handler

import (
	"strings"

	"github.com/gin-gonic/gin"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// GetClientVersion 公开返回客户端版本强更配置；platform 缺省读取 X-Platform，再回退 all。
func (h *Handlers) GetClientVersion(c *gin.Context) {
	if h.Config == nil {
		httpx.Fail(c, errcode.Internal, "service unavailable")
		return
	}
	platform := strings.TrimSpace(c.Query("platform"))
	if platform == "" {
		platform = strings.TrimSpace(c.GetHeader("X-Platform"))
	}
	resp, err := h.Config.GetClientVersion(c.Request.Context(), &configv1.GetClientVersionRequest{Platform: platform})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"platform":       resp.GetPlatform(),
		"min_version":    resp.GetMinVersion(),
		"latest_version": resp.GetLatestVersion(),
		"force_update":   resp.GetForceUpdate(),
		"download_url":   resp.GetDownloadUrl(),
		"announcement":   resp.GetAnnouncement(),
	})
}

// ListFeatureFlags 返回当前登录玩家可见的功能开关列表，由网关按 Region/白名单/百分比判定。
func (h *Handlers) ListFeatureFlags(c *gin.Context) {
	flags := []gin.H{}
	if h.Governance != nil {
		visible := h.Governance.VisibleFeatureFlags(c.Request.Context(), httpx.Region(c), httpx.PlayerID(c))
		flags = make([]gin.H, 0, len(visible))
		for _, f := range visible {
			flags = append(flags, gin.H{"name": f.Name, "description": f.Description})
		}
	}
	httpx.OK(c, gin.H{"flags": flags})
}
