package httpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"ngame/pkg/auth"
	"ngame/pkg/errcode"
)

const (
	// ContextPlayerID 是玩家 ID 在 gin.Context 中的键。
	ContextPlayerID = "player_id"
	// ContextRequestID 是请求 ID 在 gin.Context 中的键。
	ContextRequestID = "request_id"
	// ContextRegion 是玩家归属 Region 在 gin.Context 中的键。
	ContextRegion = "region"
)

// idPrefix 是进程启动时生成的随机前缀，配合进程内递增序号生成请求 ID。
// 高 QPS 下避免每请求调用 crypto/rand 的系统开销。
var idPrefix = func() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}()

var requestSeq atomic.Uint64

// nextRequestID 生成轻量请求 ID：进程随机前缀 + 时间戳 + 递增序号。
func nextRequestID() string {
	return idPrefix + "-" + strconv.FormatInt(time.Now().UnixMilli(), 36) + "-" + strconv.FormatUint(requestSeq.Add(1), 36)
}

// RequestID 为每个请求生成唯一 ID，写入响应头并放入上下文，便于日志串联。
// 若上游已传入 X-Request-ID 则直接透传，便于跨网关链路追踪。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" {
			id = nextRequestID()
		}
		c.Set(ContextRequestID, id)
		c.Header("X-Request-ID", id)
		c.Next()
	}
}

// Recovery 捕获 panic，返回统一错误响应。
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				Abort(c, http.StatusInternalServerError, errcode.Internal, "internal error")
			}
		}()
		c.Next()
	}
}

// ClaimsValidator 在 JWT 签名/有效期校验通过后执行附加校验（如会话版本与封禁状态）。
// 返回非 nil 时中间件返回 401，错误文本作为响应消息；返回 nil 表示放行。
type ClaimsValidator func(ctx context.Context, claims *auth.Claims) error

// JWTAuth 校验 Authorization 头中的 JWT，并把玩家 ID 与归属 Region 写入上下文。
func JWTAuth(secret string) gin.HandlerFunc {
	return JWTAuthWithValidator(secret, nil)
}

// JWTAuthWithValidator 在 JWT 解析后执行可选附加校验，用于网关接入会话版本/封禁检查。
func JWTAuthWithValidator(secret string, validate ClaimsValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "missing token")
			return
		}
		claims, err := auth.Parse(secret, strings.TrimPrefix(header, "Bearer "))
		if err != nil {
			Abort(c, http.StatusUnauthorized, errcode.Unauthorized, "invalid token")
			return
		}
		if validate != nil {
			if err := validate(c.Request.Context(), claims); err != nil {
				msg := err.Error()
				if msg == "" {
					msg = "invalid session"
				}
				Abort(c, http.StatusUnauthorized, errcode.Unauthorized, msg)
				return
			}
		}
		c.Set(ContextPlayerID, claims.PlayerID)
		if claims.Region != "" {
			c.Set(ContextRegion, claims.Region)
		}
		c.Next()
	}
}

// RateLimit 提供进程内全局令牌桶限流，用于挡住单实例瞬时尖峰。
// rps<=0 时不做限制，方便按 Pod 规格通过配置关闭/调整。
func RateLimit(rps float64, burst int) gin.HandlerFunc {
	if rps <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	if burst < 1 {
		burst = 1
	}
	limiter := rate.NewLimiter(rate.Limit(rps), burst)
	return func(c *gin.Context) {
		if !limiter.Allow() {
			Abort(c, http.StatusTooManyRequests, errcode.TooManyRequests, "too many requests")
			return
		}
		c.Next()
	}
}

// PlayerID 从上下文取出已认证的玩家 ID。
func PlayerID(c *gin.Context) int64 {
	v, ok := c.Get(ContextPlayerID)
	if !ok {
		return 0
	}
	id, _ := v.(int64)
	return id
}

// Region 从上下文取出 JWT 中携带的玩家归属 Region。
func Region(c *gin.Context) string {
	v, ok := c.Get(ContextRegion)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}
