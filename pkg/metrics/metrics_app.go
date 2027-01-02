package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// AppWorkerRunning 标记后台任务是否仍在运行，用于发现意外退出的 worker。
	// 标签只使用注册时固定的任务名，避免高基数。
	AppWorkerRunning = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "app_worker_running",
		Help: "Whether an application background worker is still running (1|0).",
	}, []string{"worker"})

	// AppWorkerLastSuccess 是后台任务最近一次成功执行的时间戳（Unix 秒）。
	AppWorkerLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "app_worker_last_success_timestamp_seconds",
		Help: "Unix timestamp of the last successful application worker run.",
	}, []string{"worker"})

	// AppWorkerConsecutiveFailures 统计后台任务连续失败轮数，成功一轮后归零。
	AppWorkerConsecutiveFailures = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "app_worker_consecutive_failures",
		Help: "Consecutive failed runs of an application background worker.",
	}, []string{"worker"})
)
