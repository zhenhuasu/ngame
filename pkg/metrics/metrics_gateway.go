package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// SessionCheckTotal 统计网关会话校验结果：ok/mismatch/banned/fail_open。
	SessionCheckTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_session_check_total",
		Help: "Total gateway session checks by result (ok|mismatch|banned|fail_open).",
	}, []string{"result"})

	// ClientVersionChecksTotal 统计网关客户端版本校验结果：ok/rejected/missing_header/degraded。
	ClientVersionChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "client_version_checks_total",
		Help: "Total gateway client version checks by result.",
	}, []string{"result"})

	// ClientVersionRejectsTotal 统计因版本过低/强更被拦截的次数，按平台区分。
	ClientVersionRejectsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "client_version_rejects_total",
		Help: "Total gateway requests rejected for outdated client version by platform.",
	}, []string{"platform"})

	// FeatureFlagChecksTotal 统计功能开关判定结果：enabled/disabled/degraded。
	FeatureFlagChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "feature_flag_checks_total",
		Help: "Total feature flag evaluations by result (enabled|disabled|degraded).",
	}, []string{"result"})
)
