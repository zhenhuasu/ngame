package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// ShopPurchaseTotal 统计虚拟商店购买结果：
	// ok=下单并发货成功，duplicate=幂等重放，rejected=限购/余额不足等业务拒绝，failed=依赖异常。
	ShopPurchaseTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shop_purchase_total",
		Help: "Total shop purchases by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// ShopCompensateTotal 统计后台订单补偿动作：
	// retry_deliver=重试已扣款未发货订单，close_created=关闭超时未扣款订单，failed=补偿失败。
	ShopCompensateTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "shop_compensate_total",
		Help: "Total shop order compensation actions (retry_deliver|close_created|failed).",
	}, []string{"action"})
)
