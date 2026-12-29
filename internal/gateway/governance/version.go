package governance

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
	"ngame/pkg/metrics"
	"ngame/pkg/version"
)

// exemptPaths 是始终豁免客户端版本强更校验的路径前缀。
//
// 版本查询接口、登录注册、支付回调与管理端接口不受强更拦截，
// 避免客户端在低版本时无法查询升级信息或无法重新登录。
var exemptPaths = []string{
	"/healthz",
	"/api/v1/config/client-version",
	"/api/v1/auth/",
	"/api/v1/payment/notify",
	"/api/v1/admin/",
}

// Middleware 返回客户端版本强更校验中间件。
//
// 规则：
//   - Enabled=false 时直接放行；
//   - 豁免路径直接放行；
//   - 缺失 X-Client-Version：默认放行，strict_header=true 时拦截；
//   - 非法版本按 0.0.0 处理，低于 min_version 或 force_update 时低于 latest_version 即拦截；
//   - config 不可用时优先使用旧缓存，无旧缓存则 fail-open 放行并打点。
func (g *Governor) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !g.Enabled() {
			c.Next()
			return
		}
		if isExemptPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		platform := normalizePlatform(c.GetHeader("X-Platform"))
		clientVersion := strings.TrimSpace(c.GetHeader("X-Client-Version"))
		if clientVersion == "" {
			if !g.cfg.StrictHeader {
				metrics.ClientVersionChecksTotal.WithLabelValues("missing_header").Inc()
				c.Next()
				return
			}
			info, err := g.clientVersion(c.Request.Context(), platform)
			if err != nil {
				metrics.ClientVersionChecksTotal.WithLabelValues("degraded").Inc()
				if g.logger != nil {
					g.logger.Warn("client version config unavailable, fail-open",
						zap.String("platform", platform), zap.Error(err))
				}
				c.Next()
				return
			}
			if info == nil {
				c.Next()
				return
			}
			rejectClientVersion(c, info, platform)
			return
		}
		info, err := g.clientVersion(c.Request.Context(), platform)
		if err != nil {
			metrics.ClientVersionChecksTotal.WithLabelValues("degraded").Inc()
			if g.logger != nil {
				g.logger.Warn("client version config unavailable, use stale or fail-open",
					zap.String("platform", platform), zap.Error(err))
			}
		}
		if info == nil {
			c.Next()
			return
		}
		if versionRejected(clientVersion, info) {
			rejectClientVersion(c, info, platform)
			return
		}
		metrics.ClientVersionChecksTotal.WithLabelValues("ok").Inc()
		c.Next()
	}
}

// isExemptPath 判断路径是否豁免版本强更校验。
func isExemptPath(path string) bool {
	for _, prefix := range exemptPaths {
		if path == prefix || (strings.HasSuffix(prefix, "/") && strings.HasPrefix(path, prefix)) {
			return true
		}
	}
	return false
}

// normalizePlatform 归一化客户端平台头，缺省按 all 处理。
func normalizePlatform(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "all"
	}
	return p
}

// versionRejected 判断当前客户端版本是否需要强更。
func versionRejected(current string, info *configv1.ClientVersionInfo) bool {
	if info.GetMinVersion() != "" && version.Compare(current, info.GetMinVersion()) < 0 {
		return true
	}
	if info.GetForceUpdate() && info.GetLatestVersion() != "" &&
		version.Compare(current, info.GetLatestVersion()) < 0 {
		return true
	}
	return false
}

// rejectClientVersion 返回 HTTP 426 与升级信息，并记录拒绝指标。
func rejectClientVersion(c *gin.Context, info *configv1.ClientVersionInfo, requestedPlatform string) {
	rejectPlatform := info.GetPlatform()
	if rejectPlatform == "" {
		rejectPlatform = requestedPlatform
	}
	metrics.ClientVersionChecksTotal.WithLabelValues("rejected").Inc()
	metrics.ClientVersionRejectsTotal.WithLabelValues(rejectPlatform).Inc()
	c.AbortWithStatusJSON(http.StatusUpgradeRequired, httpx.Response{
		Code: errcode.UpgradeRequired,
		Msg:  "client version too old, please upgrade",
		Data: gin.H{
			"platform":       info.GetPlatform(),
			"min_version":    info.GetMinVersion(),
			"latest_version": info.GetLatestVersion(),
			"force_update":   info.GetForceUpdate(),
			"download_url":   info.GetDownloadUrl(),
			"announcement":   info.GetAnnouncement(),
		},
	})
}

// clientVersion 读取指定平台的版本配置，先查本地缓存再回源 config。
//
// 返回 err 且 info 非 nil 表示下游失败但存在旧缓存，调用方仍可按旧缓存策略判定；
// 返回 err 且 info 为 nil 时由中间件 fail-open 放行。
func (g *Governor) clientVersion(ctx context.Context, platform string) (*configv1.ClientVersionInfo, error) {
	if g == nil || g.config == nil {
		return nil, errConfigUnavailable
	}
	now := time.Now()
	g.verMu.Lock()
	entry, ok := g.versionCache[platform]
	if ok && now.Before(entry.expires) {
		g.verMu.Unlock()
		return entry.info, nil
	}
	stale := entry.info
	g.verMu.Unlock()

	callCtx, cancel := rpcContext(ctx)
	defer cancel()
	info, err := g.config.GetClientVersion(callCtx, &configv1.GetClientVersionRequest{Platform: platform})
	if err != nil || info == nil {
		if err == nil {
			err = errConfigUnavailable
		}
		return stale, err
	}
	g.verMu.Lock()
	g.versionCache[platform] = versionCacheEntry{info: info, expires: now.Add(g.clientVersionCacheTTL())}
	g.verMu.Unlock()
	return info, nil
}
