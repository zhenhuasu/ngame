package httpx

import "github.com/gin-gonic/gin"

const (
	// ContextAdminID 是已认证管理员 ID 在 gin.Context 中的键；静态 X-Admin-Token 为 0。
	ContextAdminID = "admin_id"
	// ContextAdminUsername 是已认证管理员用户名在 gin.Context 中的键。
	ContextAdminUsername = "admin_username"
	// ContextAdminPermissions 是已认证管理员权限点集合在 gin.Context 中的键。
	ContextAdminPermissions = "admin_permissions"
	// ContextAdminStatic 标记当前请求是否使用静态 X-Admin-Token（break-glass 超级管理员）。
	ContextAdminStatic = "admin_static"
	// ContextAdminKey 是限流用的安全管理员标识；绝不写入明文会话 token。
	ContextAdminKey = "admin_key"
)

// AdminID 从上下文读取管理员 ID；未认证或静态 token 返回 0。
func AdminID(c *gin.Context) int64 {
	v, ok := c.Get(ContextAdminID)
	if !ok {
		return 0
	}
	id, _ := v.(int64)
	return id
}

// AdminUsername 从上下文读取管理员用户名；未认证时返回空串，由调用方回退默认操作人。
func AdminUsername(c *gin.Context) string {
	v, ok := c.Get(ContextAdminUsername)
	if !ok {
		return ""
	}
	name, _ := v.(string)
	return name
}

// AdminPermissions 从上下文读取管理员权限点集合。
func AdminPermissions(c *gin.Context) []string {
	v, ok := c.Get(ContextAdminPermissions)
	if !ok {
		return nil
	}
	perms, _ := v.([]string)
	return perms
}

// IsAdminStatic 判断当前管理端请求是否由静态 X-Admin-Token 鉴权。
func IsAdminStatic(c *gin.Context) bool {
	v, ok := c.Get(ContextAdminStatic)
	if !ok {
		return false
	}
	flag, _ := v.(bool)
	return flag
}

// AdminKey 返回限流使用的安全管理员 key；未认证返回空串。
func AdminKey(c *gin.Context) string {
	v, ok := c.Get(ContextAdminKey)
	if !ok {
		return ""
	}
	key, _ := v.(string)
	return key
}
