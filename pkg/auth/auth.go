package auth

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims 是网关与各服务共享的令牌载荷。
type Claims struct {
	PlayerID int64 `json:"pid"`
	// Region 是玩家归属 Region，用于多 Region 部署时把请求路由回 home Region。
	Region string `json:"reg,omitempty"`
	// SessionVersion 是签发时的账号会话版本；旧 token 缺少该字段时解析为 0，
	// 网关按 1 处理以保持灰度兼容。
	SessionVersion int64 `json:"sv"`
	jwt.RegisteredClaims
}

// Sign 为玩家签发 JWT（不含 Region，兼容单 Region/本地开发）。
func Sign(secret string, playerID int64, ttl time.Duration) (string, error) {
	return SignWithRegion(secret, playerID, "", ttl)
}

// SignWithRegion 为玩家签发带归属 Region 的 JWT，默认会话版本 1。
func SignWithRegion(secret string, playerID int64, region string, ttl time.Duration) (string, error) {
	return SignWithSession(secret, playerID, region, 1, ttl)
}

// SignWithSession 为玩家签发带归属 Region 与会话版本的 JWT。
// 非正版本按 1 处理，避免账号旧数据缺省版本导致刚签发的 token 立即被判定过期。
func SignWithSession(secret string, playerID int64, region string, sessionVersion int64, ttl time.Duration) (string, error) {
	if sessionVersion <= 0 {
		sessionVersion = 1
	}
	claims := Claims{
		PlayerID:       playerID,
		Region:         region,
		SessionVersion: sessionVersion,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secret))
}

// Parse 校验并解析 JWT，返回其中的声明。
func Parse(secret, tokenStr string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, func(t *jwt.Token) (any, error) {
		// 只接受 HMAC 签名，防止 alg 混淆攻击
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return []byte(secret), nil
	})
	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token")
	}
	return claims, nil
}
