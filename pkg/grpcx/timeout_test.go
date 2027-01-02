package grpcx

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"

	"ngame/pkg/config"
)

// TestTimeoutPolicyResolutionOrder 验证超时解析优先级：
// 调用方已有 deadline > 方法级覆盖 > 调用层 tier > 全局默认。
func TestTimeoutPolicyResolutionOrder(t *testing.T) {
	policy := TimeoutPolicy{
		Default: 5 * time.Second,
		Fast:    1 * time.Second,
		Normal:  3 * time.Second,
		Heavy:   5 * time.Second,
		MethodTimeouts: map[string]time.Duration{
			"/svc/Method": 800 * time.Millisecond,
		},
	}
	cases := []struct {
		name   string
		ctx    context.Context
		method string
		want   time.Duration
	}{
		{name: "default", ctx: context.Background(), method: "/svc/Other", want: 5 * time.Second},
		{name: "fast tier", ctx: WithCallTier(context.Background(), TierFast), method: "/svc/Other", want: time.Second},
		{name: "normal tier", ctx: WithCallTier(context.Background(), TierNormal), method: "/svc/Other", want: 3 * time.Second},
		{name: "heavy tier", ctx: WithCallTier(context.Background(), TierHeavy), method: "/svc/Other", want: 5 * time.Second},
		{name: "method override wins over tier", ctx: WithCallTier(context.Background(), TierFast), method: "/svc/Method", want: 800 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.timeoutFor(tc.ctx, tc.method); got != tc.want {
				t.Fatalf("timeoutFor=%v want %v", got, tc.want)
			}
		})
	}
}

// TestTimeoutInterceptorSetsDeadline 验证拦截器仅在无 deadline 时补齐，并保留调用方已有 deadline。
func TestTimeoutInterceptorSetsDeadline(t *testing.T) {
	policy := TimeoutPolicy{Default: 5 * time.Second, Fast: time.Second, Normal: 3 * time.Second, Heavy: 5 * time.Second}
	call := func(ctx context.Context, method string) time.Duration {
		var remaining time.Duration
		err := policy.Interceptor()(ctx, method, nil, nil, nil, func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			if dl, ok := ctx.Deadline(); ok {
				remaining = time.Until(dl)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("interceptor: %v", err)
		}
		return remaining
	}

	got := call(WithCallTier(context.Background(), TierFast), "/svc/Fast")
	if got <= 0 || got > time.Second {
		t.Fatalf("fast deadline remaining=%v want (0,1s]", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got = call(ctx, "/svc/Existing")
	if got <= 0 || got > 50*time.Millisecond {
		t.Fatalf("existing deadline should be preserved, remaining=%v", got)
	}
}

// TestNewTimeoutPolicyDefaultsAndOverrides 验证配置到策略的转换：未配置项保留默认值。
func TestNewTimeoutPolicyDefaultsAndOverrides(t *testing.T) {
	def := NewTimeoutPolicy(config.RPCConfig{})
	if def.Default != 5*time.Second || def.Fast != time.Second || def.Normal != 3*time.Second || def.Heavy != 5*time.Second {
		t.Fatalf("defaults unexpected: %+v", def)
	}
	custom := NewTimeoutPolicy(config.RPCConfig{
		DefaultTimeoutMS: 4000,
		NormalTimeoutMS:  2500,
		MethodTimeoutsMS: map[string]int{"/svc/X": 900, "/svc/Skip": 0},
	})
	if custom.Default != 4*time.Second || custom.Normal != 2500*time.Millisecond || custom.Fast != time.Second {
		t.Fatalf("custom unexpected: %+v", custom)
	}
	if custom.MethodTimeouts["/svc/X"] != 900*time.Millisecond {
		t.Fatalf("method override unexpected: %+v", custom.MethodTimeouts)
	}
	if _, ok := custom.MethodTimeouts["/svc/Skip"]; ok {
		t.Fatalf("non-positive method timeout should be ignored: %+v", custom.MethodTimeouts)
	}
}
