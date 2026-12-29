// Package errcode 定义统一的业务错误码与错误类型。
//
// HTTP 层把 *Error 映射为统一响应体；gRPC 层通过 status 传递错误信息。
package errcode

import "fmt"

// 业务错误码。与 HTTP 状态码解耦，便于客户端做分支处理。
const (
	OK              = 0
	InvalidArgument = 40000
	Unauthorized    = 40100
	Forbidden       = 40300
	NotFound        = 40400
	Conflict        = 40900
	UpgradeRequired = 42600
	TooManyRequests = 42900
	Internal        = 50000
)

// Error 是携带业务码的错误。
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("code=%d msg=%s", e.Code, e.Msg)
}

// New 构造业务错误。
func New(code int, msg string) *Error {
	return &Error{Code: code, Msg: msg}
}

// 常用错误。返回新实例，避免调用方修改共享状态。
func ErrInvalidArgument(msg string) *Error { return New(InvalidArgument, msg) }
func ErrUnauthorized(msg string) *Error    { return New(Unauthorized, msg) }
func ErrForbidden(msg string) *Error       { return New(Forbidden, msg) }
func ErrNotFound(msg string) *Error        { return New(NotFound, msg) }
func ErrConflict(msg string) *Error        { return New(Conflict, msg) }
func ErrInternal(msg string) *Error        { return New(Internal, msg) }
