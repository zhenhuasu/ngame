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
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"token": resp.GetToken(), "player_id": resp.GetPlayerId()})
}
