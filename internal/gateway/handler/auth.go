package handler

import (
	"github.com/gin-gonic/gin"

	accountv1 "ngame/api/gen/go/account/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

type guestLoginReq struct {
	DeviceID string `json:"device_id" binding:"required"`
}

// GuestLogin 游客登录。
func (h *Handlers) GuestLogin(c *gin.Context) {
	var req guestLoginReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Account.GuestLogin(c.Request.Context(), &accountv1.GuestLoginRequest{DeviceId: req.DeviceID})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"token": resp.GetToken(), "player_id": resp.GetPlayerId()})
}

type registerReq struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// Register 注册账号。
func (h *Handlers) Register(c *gin.Context) {
	var req registerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Account.Register(c.Request.Context(), &accountv1.RegisterRequest{
		Username: req.Username,
		Password: req.Password,
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"player_id": resp.GetPlayerId()})
}

// Login 账号登录。
func (h *Handlers) Login(c *gin.Context) {
	var req registerReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Account.Login(c.Request.Context(), &accountv1.LoginRequest{
		Username: req.Username,
		Password: req.Password,
		ClientIp: c.ClientIP(),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"token": resp.GetToken(), "player_id": resp.GetPlayerId()})
}

// Logout 递增当前账号会话版本使所有旧 JWT 失效，并清理当前网关的会话缓存。
func (h *Handlers) Logout(c *gin.Context) {
	playerID := httpx.PlayerID(c)
	resp, err := h.Account.Logout(c.Request.Context(), &accountv1.LogoutRequest{PlayerId: playerID})
	if err != nil {
		fail(c, err)
		return
	}
	// account 已删除 Redis 会话缓存并递增版本；这里同步清理当前实例本地缓存，
	// 保证本次请求所持 token 在下一次请求立即被拒绝，而无需等待本地 TTL。
	if h.Session != nil {
		h.Session.Invalidate(c.Request.Context(), playerID)
	}
	httpx.OK(c, gin.H{"ok": resp.GetOk(), "session_version": resp.GetSessionVersion()})
}

type bindAccountReq struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// BindAccount 将当前游客账号绑定用户名/密码，保留原 player_id 与进度。
func (h *Handlers) BindAccount(c *gin.Context) {
	var req bindAccountReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	resp, err := h.Account.BindAccount(c.Request.Context(), &accountv1.BindAccountRequest{
		PlayerId: httpx.PlayerID(c),
		Username: req.Username,
		Password: req.Password,
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ok": true, "player_id": resp.GetPlayerId(), "username": resp.GetUsername()})
}
