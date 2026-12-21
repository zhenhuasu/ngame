package httpx

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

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
)

// RequestID 为每个请求生成唯一 ID，写入响应头并放入上下文，便于日志串联。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			id = hex.EncodeToString(b)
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

// JWTAuth 校验 Authorization 头中的 JWT，并把玩家 ID 写入上下文。
func JWTAuth(secret string) gin.HandlerFunc {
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
		c.Set(ContextPlayerID, claims.PlayerID)
		c.Next()
	}
}

// RateLimit 提供进程内令牌桶限流。
//
// 说明：这是单机限流，生产多实例场景应替换为基于 Redis 的分布式限流。
func RateLimit(rps float64, burst int) gin.HandlerFunc {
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
