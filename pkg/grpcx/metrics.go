package grpcx

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"ngame/pkg/metrics"
)

// MetricsServerInterceptor 采集服务端 gRPC 调用次数与耗时。
func MetricsServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		code := status.Code(err).String()
		metrics.GRPCRequestsTotal.WithLabelValues(info.FullMethod, code).Inc()
		metrics.GRPCDuration.WithLabelValues(info.FullMethod).Observe(time.Since(start).Seconds())
		return resp, err
	}
}

// MetricsClientInterceptor 采集客户端 gRPC 调用次数与耗时。
func MetricsClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		start := time.Now()
		err := invoker(ctx, method, req, reply, cc, opts...)
		code := status.Code(err).String()
		metrics.GRPCRequestsTotal.WithLabelValues(method, code).Inc()
		metrics.GRPCDuration.WithLabelValues(method).Observe(time.Since(start).Seconds())
		return err
	}
}
