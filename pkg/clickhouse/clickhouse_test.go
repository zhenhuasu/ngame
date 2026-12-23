package clickhouse

import "testing"

// TestNormalizeAddrs 验证配置展开产生的空地址会被过滤，避免传入驱动导致连接异常。
func TestNormalizeAddrs(t *testing.T) {
	got := normalizeAddrs([]string{"127.0.0.1:9000", "", "clickhouse:9000"})
	if len(got) != 2 || got[0] != "127.0.0.1:9000" || got[1] != "clickhouse:9000" {
		t.Fatalf("unexpected addrs: %v", got)
	}
}
