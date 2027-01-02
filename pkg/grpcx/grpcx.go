// Package grpcx 提供 gRPC 服务端/客户端通用拦截器与构造工具。
package grpcx

import (
	"context"
	"runtime/debug"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"ngame/pkg/circuitbreaker"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/tracing"
)

// DefaultCallTimeout 是下游 gRPC 调用的默认超时，避免慢下游无限占用连接与 goroutine。
const DefaultCallTimeout = 5 * time.Second

// slowThresholdNanos 控制慢调用日志阈值（纳秒），默认 500ms。
var slowThresholdNanos atomic.Int64

func init() {
	slowThresholdNanos.Store(int64(500 * time.Millisecond))
}

// SetSlowThreshold 设置慢调用日志阈值。各服务启动时可结合配置调用。
func SetSlowThreshold(d time.Duration) {
	if d > 0 {
		slowThresholdNanos.Store(int64(d))
	}
}

// slowThreshold 返回当前慢调用阈值。
func slowThreshold() time.Duration {
	return time.Duration(slowThresholdNanos.Load())
}

// NewServer 构造带链路追踪、recover、指标与日志拦截器的 gRPC 服务端。
//
// 追踪使用 StatsHandler 而非拦截器：它是 otelgrpc 官方推荐方式，
// 能覆盖流式调用，并且会把 traceparent 从下游上下文中提取出来。
func NewServer(logger *zap.Logger) *grpc.Server {
	return grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		// 与客户端 keepalive 配合，允许长连接复用并防止半开连接堆积
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    60 * time.Second,
			Timeout: 20 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.ChainUnaryInterceptor(
			RecoveryServerInterceptor(logger),
			MetricsServerInterceptor(),
			LoggingServerInterceptor(logger),
		),
	)
}

// Dial 构造使用 etcd resolver 的客户端连接，使用默认 5s 超时策略。
// target 形如 etcd:///local/account，由 registry 注册的 resolver 解析。
// breaker 为 nil 时不做熔断。
//
// 显式启用 round_robin：默认 pick_first 会把同一网关 Pod 的请求全部压到单个下游实例，
// 多副本部署时无法水平扩展。
func Dial(target string, logger *zap.Logger, breaker *circuitbreaker.Manager) (*grpc.ClientConn, error) {
	return DialWithPolicy(target, logger, breaker, DefaultTimeoutPolicy())
}

// DialWithPolicy 构造带分级超时策略的下游 gRPC 连接。
//
// 由 app.OpenNode 与网关客户端工厂注入配置生成的 TimeoutPolicy，
// 业务层通过 grpcx.WithCallTier 声明 fast/normal/heavy，无需散落硬编码超时。
func DialWithPolicy(target string, logger *zap.Logger, breaker *circuitbreaker.Manager, policy TimeoutPolicy) (*grpc.ClientConn, error) {
	interceptors := make([]grpc.UnaryClientInterceptor, 0, 4)
	interceptors = append(interceptors, policy.Interceptor())
	if breaker != nil {
		interceptors = append(interceptors, breaker.UnaryClientInterceptor())
	}
	interceptors = append(interceptors, MetricsClientInterceptor(), LoggingClientInterceptor(logger))
	return grpc.NewClient(
		target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig":[{"round_robin":{}}]}`),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithChainUnaryInterceptor(interceptors...),
	)
}

// TimeoutClientInterceptor 为没有 deadline 的调用补充默认超时；
// 调用方显式设置的 deadline 优先，避免覆盖业务自定义超时。
func TimeoutClientInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok && timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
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

// LoggingServerInterceptor 记录服务端错误与慢调用。
//
// 高 QPS 下全量打印成功调用日志会产生每秒百万级日志，因此只记录：
//   - 失败调用（任意非 OK 状态码）；
//   - 耗时超过慢阈值的调用。
func LoggingServerInterceptor(logger *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		// 注入完整方法名供 errs.Internal 记录内部错误日志时关联具体接口。
		ctx = errs.WithMethod(ctx, info.FullMethod)
		start := time.Now()
		resp, err := handler(ctx, req)
		cost := time.Since(start)
		if err == nil && cost < slowThreshold() {
			return resp, err
		}
		fields := []zap.Field{
			zap.String("method", info.FullMethod),
			zap.Duration("cost", cost),
			zap.String("code", status.Code(err).String()),
			zap.String("trace_id", tracing.TraceID(ctx)),
		}
		if err != nil {
			fields = append(fields, zap.Error(err))
			logger.Warn("grpc server error", fields...)
		} else {
			logger.Info("grpc server slow", fields...)
		}
		return resp, err
	}
}

// LoggingClientInterceptor 记录客户端错误与慢调用，采样策略同服务端。
func LoggingClientInterceptor(logger *zap.Logger) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		start := time.Now()
		err := invoker(ctx, method, req, reply, cc, opts...)
		cost := time.Since(start)
		if err == nil && cost < slowThreshold() {
			return err
		}
		fields := []zap.Field{
			zap.String("method", method),
			zap.Duration("cost", cost),
			zap.String("code", status.Code(err).String()),
			zap.String("trace_id", tracing.TraceID(ctx)),
		}
		if err != nil {
			fields = append(fields, zap.Error(err))
			logger.Warn("grpc client error", fields...)
		} else {
			logger.Info("grpc client slow", fields...)
		}
		return err
	}
}
