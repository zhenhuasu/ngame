package idgen

import (
	"hash/fnv"
	"os"
	"strconv"
)

// NodeFromHost 返回本实例使用的雪花节点号。
//
// 本地/单实例运行时返回 defaultNode，保持调试时 ID 可预测；
// 在 Kubernetes 多副本环境（存在 KUBERNETES_SERVICE_HOST）下每个 Pod 主机名不同，
// 对主机名做哈希得到 [0,1023] 的节点号，避免同一毫秒不同副本生成重复 ID。
// 也可通过 SNOWFLAKE_NODE 环境变量显式指定。
func NodeFromHost(defaultNode int64) int64 {
	if raw := os.Getenv("SNOWFLAKE_NODE"); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 && v <= nodeMax {
			return v
		}
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return defaultNode
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return defaultNode
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	return int64(h.Sum32() % uint32(nodeMax+1))
}
