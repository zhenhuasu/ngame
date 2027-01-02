package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// GlobalMailClaimTotal 统计全服邮件领取结果：ok/duplicate/rejected/failed。
	GlobalMailClaimTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mail_global_claim_total",
		Help: "Total global mail claims by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// AnnouncementListTotal 统计公告列表查询结果：ok/failed。
	AnnouncementListTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "announcement_list_total",
		Help: "Total announcement list requests by result (ok|failed).",
	}, []string{"result"})
)
