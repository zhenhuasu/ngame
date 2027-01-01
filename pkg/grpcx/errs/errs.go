// Package errs 提供服务层内部错误的统一包装与日志记录。
//
// 背景：服务层大量位置直接返回 status.Error(codes.Internal, "...")，把原始 error 丢弃，
// 线上排障只能看到泛化消息；同时错误日志缺少 trace_id 与 gRPC 方法名，无法与链路关联。
//
// 设计原则：
//   - 对客户端只返回稳定的公开消息（publicMsg），不泄露 SQL、下游地址等内部细节；
//   - 服务端通过 logger 记录原始 error、gRPC 方法名（由拦截器注入 ctx）与 trace_id；
//   - 返回的 gRPC 状态码与消息与改造前完全一致，保持接口契约与既有测试兼容。
package errs

import (
	"context"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"ngame/pkg/tracing"
)

// methodCtxKey 是 gRPC 方法名在 context 中的私有键类型，避免与其他包键冲突。
type methodCtxKey struct{}

// WithMethod 把当前 gRPC 完整方法名写入 context，供错误日志关联具体接口。
//
// 由 grpcx.LoggingServerInterceptor 在调用 handler 前注入；单测直接调用服务方法时无此值，
// 日志会退化为仅记录 trace_id/原始错误。
func WithMethod(ctx context.Context, method string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, methodCtxKey{}, method)
}

// Method 返回 context 中记录的 gRPC 方法名，未注入时返回空字符串。
func Method(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if m, ok := ctx.Value(methodCtxKey{}).(string); ok {
		return m
	}
	return ""
}

// Internal 记录内部错误的原始原因并返回安全的 gRPC Internal 状态。
//
// publicMsg 会原样返回给客户端（沿用各接口既有文案）；err 仅写入服务端日志。
// logger 为 nil 时跳过日志但仍返回状态，避免测试或未配置日志的调用路径 panic。
func Internal(ctx context.Context, logger *zap.Logger, publicMsg string, err error) error {
	if logger != nil {
		fields := make([]zap.Field, 0, 4)
		fields = append(fields, zap.String("public_message", publicMsg))
		if method := Method(ctx); method != "" {
			fields = append(fields, zap.String("method", method))
		}
		fields = append(fields, zap.String("trace_id", tracing.TraceID(ctx)))
		if err != nil {
			fields = append(fields, zap.Error(err))
		}
		logger.Error("service internal error", fields...)
	}
	return status.Error(codes.Internal, publicMsg)
}
