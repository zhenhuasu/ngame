package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestExpand 验证 ${VAR} 与 ${VAR:-default} 展开，以及 DSN 中的特殊字符不被误解析。
func TestExpand(t *testing.T) {
	t.Setenv("NGAME_TEST_VAR", "hello")
	if got := expand("${NGAME_TEST_VAR}"); got != "hello" {
		t.Fatalf("got %q want hello", got)
	}
	if got := expand("${NGAME_TEST_MISSING:-fallback}"); got != "fallback" {
		t.Fatalf("got %q want fallback", got)
	}
	dsn := "root:root@tcp(127.0.0.1:3306)/ngame?charset=utf8mb4&parseTime=True&loc=Local"
	if got := expand("${NGAME_TEST_MISSING_DSN:-" + dsn + "}"); got != dsn {
		t.Fatalf("got %q want %q", got, dsn)
	}
	// 环境变量存在但为空时回退到默认值
	t.Setenv("NGAME_TEST_EMPTY", "")
	if got := expand("${NGAME_TEST_EMPTY:-default}"); got != "default" {
		t.Fatalf("got %q want default", got)
	}
}

// TestLoad 验证从 YAML 文件加载配置并展开环境变量。
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := `
env: local
service: account
grpc_addr: ":9101"
etcd:
  endpoints:
    - "${NGAME_TEST_ETCD:-127.0.0.1:2379}"
jwt:
  secret: "${NGAME_TEST_SECRET:-dev-secret}"
  expire_hours: 12
battle:
  battle_ttl_seconds: 7200
  verify_enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NGAME_TEST_ETCD", "10.0.0.5:2379")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Service != "account" || cfg.GRPCAddr != ":9101" {
		t.Fatalf("unexpected service config: %+v", cfg)
	}
	if len(cfg.Etcd.Endpoints) != 1 || cfg.Etcd.Endpoints[0] != "10.0.0.5:2379" {
		t.Fatalf("unexpected etcd endpoints: %v", cfg.Etcd.Endpoints)
	}
	if cfg.JWT.Secret != "dev-secret" || cfg.JWT.ExpireHours != 12 {
		t.Fatalf("unexpected jwt config: %+v", cfg.JWT)
	}
	if cfg.Battle.BattleTTLSeconds != 7200 || !cfg.Battle.VerifyEnabled {
		t.Fatalf("unexpected battle config: %+v", cfg.Battle)
	}
}
