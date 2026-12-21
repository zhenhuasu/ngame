// Package grpcx 提供 gRPC 服务端/客户端通用拦截器与构造工具。
package grpcx

import (
	"context"
	"runtime/debug"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"ngame/pkg/circuitbreaker"
	"ngame/pkg/tracing"
)

// NewServer 构造带链路追踪、recover、指标与日志拦截器的 gRPC 服务端。
//
// 追踪使用 StatsHandler 而非拦截器：它是 otelgrpc 官方推荐方式，
// 能覆盖流式调用，并且会把 traceparent 从下游上下文中提取出来。
func NewServer(logger *zap.Logger) *grpc.Server {
	return grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.ChainUnaryInterceptor(
			RecoveryServerInterceptor(logger),
			MetricsServerInterceptor(),
			LoggingServerInterceptor(logger),
		),
	)
}

// Dial 构造使用 etcd resolver 的客户端连接。
// target 形如 etcd:///local/account，由 registry 注册的 resolver 解析。
// breaker 为 nil 时不做熔断。
func Dial(target string, logger *zap.Logger, breaker *circuitbreaker.Manager) (*grpc.ClientConn, error) {
	interceptors := make([]grpc.UnaryClientInterceptor, 0, 3)
	if breaker != nil {
		interceptors = append(interceptors, breaker.UnaryClientInterceptor())
	}
	interceptors = append(interceptors, MetricsClientInterceptor(), LoggingClientInterceptor(logger))
	return grpc.NewClient(
		target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithChainUnaryInterceptor(interceptors...),
	)
}

// RecoveryServerInterceptor 捕获 handler panic，避免单个请求导致进程崩溃。
func RecoveryServerInterceptor(logger *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("grpc handler panic",
					zap.String("method", info.FullMethod),
					zap.Any("panic", r),
					zap.ByteString("stack", debug.Stack()),
					zap.String("trace_id", tracing.TraceID(ctx)),
				)
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return handler(ctx, req)
	}
}

// LoggingServerInterceptor 记录服务端调用耗时与错误。
func LoggingServerInterceptor(logger *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		logger.Info("grpc server",
			zap.String("method", info.FullMethod),
			zap.Duration("cost", time.Since(start)),
			zap.String("code", status.Code(err).String()),
			zap.Error(err),
			zap.String("trace_id", tracing.TraceID(ctx)),
		)
		return resp, err
	}
}

// LoggingClientInterceptor 记录客户端调用耗时与错误。
func LoggingClientInterceptor(logger *zap.Logger) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		start := time.Now()
		err := invoker(ctx, method, req, reply, cc, opts...)
		logger.Info("grpc client",
			zap.String("method", method),
			zap.Duration("cost", time.Since(start)),
			zap.String("code", status.Code(err).String()),
			zap.Error(err),
			zap.String("trace_id", tracing.TraceID(ctx)),
		)
		return err
	}
}
