package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// AccountLoginFailuresTotal 统计用户名密码登录失败次数（含未注册用户名，防枚举统一计数）。
	AccountLoginFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_failures_total",
		Help: "Total failed username/password login attempts.",
	})

	// AccountLoginLockedTotal 统计触发账号登录锁定的次数。
	AccountLoginLockedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_locked_total",
		Help: "Total times a username was temporarily locked after repeated login failures.",
	})

	// AccountLoginLockDependencyFailOpenTotal 统计登录锁定依赖（Redis）故障时降级放行的次数。
	AccountLoginLockDependencyFailOpenTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_lock_dependency_fail_open_total",
		Help: "Total login lock dependency failures that were fail-open allowed.",
	})
)
