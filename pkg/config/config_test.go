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

// TestLoadPhase2 验证阶段二新增的消息/分析/保留策略/迁移开关配置能正确解析。
func TestLoadPhase2(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := `
env: prod
service: analytics
mysql:
  dsn: "u:p@tcp(vtgate:15306)/ngame"
  auto_migrate: false
mq:
  driver: kafka
  brokers: ["kafka:9092"]
  topic_prefix: "ngame."
kafka:
  required_acks: all
  compression: snappy
clickhouse:
  enabled: true
  addrs: ["clickhouse:9000", ""]
  database: ngame
  batch_size: 500
  flush_interval_ms: 1000
retention:
  outbox_published_hours: 24
  battle_record_days: 30
  ledger_days: 180
  global_mail_claim_days: 45
mail:
  async_item_grant: true
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.MySQL.AutoMigrateEnabled() {
		t.Fatal("auto_migrate=false should disable AutoMigrate")
	}
	if cfg.MQ.Driver != "kafka" || len(cfg.MQ.Brokers) != 1 {
		t.Fatalf("unexpected mq config: %+v", cfg.MQ)
	}
	if !cfg.ClickHouse.Enabled || cfg.ClickHouse.Database != "ngame" {
		t.Fatalf("unexpected clickhouse config: %+v", cfg.ClickHouse)
	}
	if cfg.Retention.OutboxPublishedHours != 24 || cfg.Retention.LedgerDays != 180 ||
		cfg.Retention.GlobalMailClaimDays != 45 {
		t.Fatalf("unexpected retention config: %+v", cfg.Retention)
	}
	if !cfg.Mail.AsyncItemGrant {
		t.Fatal("async_item_grant should be true")
	}
	// 未配置 auto_migrate 时默认关闭，线上 schema 以迁移脚本为唯一真源
	var def MySQLConfig
	if def.AutoMigrateEnabled() {
		t.Fatal("default auto_migrate should be disabled")
	}
	explicitOn := true
	if !(MySQLConfig{AutoMigrate: &explicitOn}).AutoMigrateEnabled() {
		t.Fatal("explicit auto_migrate=true should enable AutoMigrate")
	}
	// outbox 两阶段默认启用，显式 false 可回滚旧路径
	var outboxDef OutboxConfig
	if !outboxDef.TwoPhaseEnabled() {
		t.Fatal("default outbox two_phase should be enabled")
	}
	explicitOff := false
	if (OutboxConfig{TwoPhase: &explicitOff}).TwoPhaseEnabled() {
		t.Fatal("explicit two_phase=false should disable two-phase relay")
	}
}

// TestLoadPhase2Ops 验证批次 3 新增的 global_dsn 与会话版本校验配置可解析。
func TestLoadPhase2Ops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := `
env: prod
service: mail
mysql:
  dsn: "u:p@tcp(vtgate:15306)/player_sharded"
  global_dsn: "u:p@tcp(vtgate:15306)/global"
  auto_migrate: false
jwt:
  secret: "prod-secret"
  enforce_session_version: true
  session_local_ttl_seconds: 5
  session_redis_ttl_seconds: 30
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.MySQL.GlobalDSN != "u:p@tcp(vtgate:15306)/global" {
		t.Fatalf("unexpected global_dsn: %q", cfg.MySQL.GlobalDSN)
	}
	if !cfg.JWT.EnforceSessionVersion || cfg.JWT.SessionLocalTTLSeconds != 5 || cfg.JWT.SessionRedisTTLSeconds != 30 {
		t.Fatalf("unexpected jwt session config: %+v", cfg.JWT)
	}
}

// TestLoadPhase2Rank 验证批次 4 排行榜赛季结算与异常分数上限配置可解析。
func TestLoadPhase2Rank(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := `
env: local
service: rank
rank:
  settlement_interval_seconds: 1
  settlement_lock_ttl_seconds: 30
  config_refresh_seconds: 5
  max_stars_per_stage: 3
  max_stage_score: 3000000
  max_total_stars: 900000
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Rank.SettlementIntervalSeconds != 1 || cfg.Rank.SettlementLockTTLSeconds != 30 ||
		cfg.Rank.ConfigRefreshSeconds != 5 || cfg.Rank.MaxStarsPerStage != 3 ||
		cfg.Rank.MaxStageScore != 3000000 || cfg.Rank.MaxTotalStars != 900000 {
		t.Fatalf("unexpected rank config: %+v", cfg.Rank)
	}
}

// TestLoadPhase3Governance 验证批次 C 账号安全与版本治理配置能正确解析。
func TestLoadPhase3Governance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := `
env: local
service: gateway
account_security:
  max_failures: 3
  fail_window_seconds: 300
  lock_seconds: 600
  redis_fail_closed: true
version_governance:
  enabled: true
  strict_header: true
  client_version_cache_seconds: 5
  feature_flag_cache_seconds: 7
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.AccountSecurity.MaxFailures != 3 || cfg.AccountSecurity.FailWindowSeconds != 300 ||
		cfg.AccountSecurity.LockSeconds != 600 || !cfg.AccountSecurity.RedisFailClosed {
		t.Fatalf("unexpected account_security: %+v", cfg.AccountSecurity)
	}
	if !cfg.VersionGovernance.Enabled || !cfg.VersionGovernance.StrictHeader ||
		cfg.VersionGovernance.ClientVersionCacheSeconds != 5 || cfg.VersionGovernance.FeatureFlagCacheSeconds != 7 {
		t.Fatalf("unexpected version_governance: %+v", cfg.VersionGovernance)
	}
}
