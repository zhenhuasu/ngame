// Package httpx 提供网关统一的 HTTP 响应结构与中间件。
package httpx

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"ngame/pkg/errcode"
)

// Response 是所有对外接口的统一响应体。
type Response struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data,omitempty"`
}

// OK 返回成功响应。
func OK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, Response{Code: errcode.OK, Msg: "ok", Data: data})
}

// Fail 返回业务失败响应（HTTP 200，业务码表示失败），便于客户端统一解析。
func Fail(c *gin.Context, code int, msg string) {
	c.JSON(http.StatusOK, Response{Code: code, Msg: msg})
}

// Abort 终止请求并返回指定 HTTP 状态码与业务码，用于中间件鉴权失败等场景。
func Abort(c *gin.Context, httpStatus, code int, msg string) {
	c.AbortWithStatusJSON(httpStatus, Response{Code: code, Msg: msg})
}
