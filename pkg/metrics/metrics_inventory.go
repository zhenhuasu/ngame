package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// InventoryUseItemTotal 统计道具使用结果：
	// ok=成功，duplicate=幂等重放，rejected=数量不足/配置禁用等业务拒绝，failed=依赖异常。
	InventoryUseItemTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "inventory_use_item_total",
		Help: "Total inventory item use attempts by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})
)
