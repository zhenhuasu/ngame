package grpcx

import (
	"context"
	"time"

	"google.golang.org/grpc"

	"ngame/pkg/config"
)

// TimeoutTier 表示下游 RPC 调用的超时等级，由调用层按接口特性显式声明。
type TimeoutTier int

const (
	// TierDefault 使用全局默认超时。
	TierDefault TimeoutTier = iota
	// TierFast 用于轻量查询/缓存回源等对延迟敏感且应快速失败的调用。
	TierFast
	// TierNormal 用于常规业务 RPC。
	TierNormal
	// TierHeavy 用于批量发奖、战斗校验等耗时较长的调用。
	TierHeavy
)

// 默认超时预算：局部轻量调用快失败、常规调用留余量、重链路与全局默认对齐 5s。
const (
	defaultRPCTimeout       = 5 * time.Second
	defaultFastRPCTimeout   = time.Second
	defaultNormalRPCTimeout = 3 * time.Second
	defaultHeavyRPCTimeout  = 5 * time.Second
)

// TimeoutPolicy 描述下游 gRPC 调用的超时分级与方法级覆盖策略。
type TimeoutPolicy struct {
	Default        time.Duration
	Fast           time.Duration
	Normal         time.Duration
	Heavy          time.Duration
	MethodTimeouts map[string]time.Duration
}

// DefaultTimeoutPolicy 返回内置默认超时策略，保持与旧实现 5s 默认值一致。
func DefaultTimeoutPolicy() TimeoutPolicy {
	return TimeoutPolicy{
		Default: defaultRPCTimeout,
		Fast:    defaultFastRPCTimeout,
		Normal:  defaultNormalRPCTimeout,
		Heavy:   defaultHeavyRPCTimeout,
	}
}

// NewTimeoutPolicy 将配置转换为超时策略；未配置（0）项填充内置默认值。
func NewTimeoutPolicy(cfg config.RPCConfig) TimeoutPolicy {
	p := DefaultTimeoutPolicy()
	if cfg.DefaultTimeoutMS > 0 {
		p.Default = time.Duration(cfg.DefaultTimeoutMS) * time.Millisecond
	}
	if cfg.FastTimeoutMS > 0 {
		p.Fast = time.Duration(cfg.FastTimeoutMS) * time.Millisecond
	}
	if cfg.NormalTimeoutMS > 0 {
		p.Normal = time.Duration(cfg.NormalTimeoutMS) * time.Millisecond
	}
	if cfg.HeavyTimeoutMS > 0 {
		p.Heavy = time.Duration(cfg.HeavyTimeoutMS) * time.Millisecond
	}
	if len(cfg.MethodTimeoutsMS) > 0 {
		p.MethodTimeouts = make(map[string]time.Duration, len(cfg.MethodTimeoutsMS))
		for method, ms := range cfg.MethodTimeoutsMS {
			if ms > 0 {
				p.MethodTimeouts[method] = time.Duration(ms) * time.Millisecond
			}
		}
	}
	return p
}

type callTierKey struct{}

// WithCallTier 在 context 中标记本次调用的超时等级，由客户端拦截器统一落成 deadline。
func WithCallTier(ctx context.Context, tier TimeoutTier) context.Context {
	return context.WithValue(ctx, callTierKey{}, tier)
}

// tierFromContext 读取调用层声明的超时等级。
func tierFromContext(ctx context.Context) (TimeoutTier, bool) {
	tier, ok := ctx.Value(callTierKey{}).(TimeoutTier)
	return tier, ok
}

// Interceptor 返回按策略补齐 deadline 的客户端拦截器。
//
// 解析顺序：调用方已设置的 deadline（最高优先） > 方法级覆盖 > 上下文 tier > 全局默认。
func (p TimeoutPolicy) Interceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); ok {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		timeout := p.timeoutFor(ctx, method)
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// timeoutFor 按策略解析某次调用的超时时间。
func (p TimeoutPolicy) timeoutFor(ctx context.Context, method string) time.Duration {
	if d, ok := p.MethodTimeouts[method]; ok && d > 0 {
		return d
	}
	if tier, ok := tierFromContext(ctx); ok {
		switch tier {
		case TierFast:
			if p.Fast > 0 {
				return p.Fast
			}
		case TierNormal:
			if p.Normal > 0 {
				return p.Normal
			}
		case TierHeavy:
			if p.Heavy > 0 {
				return p.Heavy
			}
		}
	}
	if p.Default > 0 {
		return p.Default
	}
	return defaultRPCTimeout
}
