package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// AdminActionsTotal 统计管理端写操作结果：action 为操作名，result 为 success/failed。
	AdminActionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "admin_actions_total",
		Help: "Total admin write actions by action and result (success|failed).",
	}, []string{"action", "result"})

	// AdminAuditWriteFailuresTotal 统计审计落库失败次数；审计失败不阻断业务但需告警排查。
	AdminAuditWriteFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "admin_audit_write_failures_total",
		Help: "Total failures while persisting admin audit logs.",
	})
)
