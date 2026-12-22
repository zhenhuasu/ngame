// Package config 负责加载服务配置。
//
// 配置以 YAML 文件为基础，加载前先做环境变量展开（支持 ${VAR} 占位），
// 这样同一份配置文件可以在不同环境通过环境变量覆盖敏感信息（如 DSN、密钥）。
package config

import (
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// EtcdConfig 服务注册发现配置。
type EtcdConfig struct {
	Endpoints []string `yaml:"endpoints"`
	TTL       int      `yaml:"ttl"` // 注册租约秒数
}

// MySQLConfig 数据库配置。
type MySQLConfig struct {
	DSN string `yaml:"dsn"`
	// ReadDSN 是只读副本 DSN。非空时 gorm dbresolver 会把非事务读路由到副本，
	// 强一致写与事务仍走主库；为空时读写同库，兼容本地开发。
	ReadDSN     string `yaml:"read_dsn"`
	MaxOpen     int    `yaml:"max_open"`
	MaxIdle     int    `yaml:"max_idle"`
	MaxLifetime int    `yaml:"max_lifetime"` // 连接最长存活秒数
}

// RedisConfig 缓存配置。
//
// Addrs 非空时启用 Redis Cluster；MasterName 非空时启用 Sentinel 主从；
// 否则退化为单实例 Addr，保证本地开发配置无需修改。
type RedisConfig struct {
	Addr       string   `yaml:"addr"`
	Addrs      []string `yaml:"addrs"`
	MasterName string   `yaml:"master_name"`
	Username   string   `yaml:"username"`
	Password   string   `yaml:"password"`
	DB         int      `yaml:"db"`
}

// NATSConfig 消息队列配置。
type NATSConfig struct {
	URL    string `yaml:"url"`
	Stream string `yaml:"stream"`
}

// JWTConfig 令牌配置。
type JWTConfig struct {
	Secret      string `yaml:"secret"`
	ExpireHours int    `yaml:"expire_hours"`
}

// LogConfig 日志配置。
type LogConfig struct {
	Level       string `yaml:"level"`
	Development bool   `yaml:"development"`
	// AccessSampleRate 控制成功且快速请求的日志采样率；错误/慢请求始终打印。
	// 未设置时：开发模式为 1.0，生产模式为 0.01，避免 50 万 QPS 下日志打爆磁盘。
	AccessSampleRate float64 `yaml:"access_sample_rate"`
	// SlowThresholdMs 为慢请求/慢调用阈值（毫秒），超过阈值始终记录日志。
	SlowThresholdMs int `yaml:"slow_threshold_ms"`
}

// BattleConfig 战斗校验相关配置。
type BattleConfig struct {
	BattleTTLSeconds   int     `yaml:"battle_ttl_seconds"`   // 战斗态 Redis TTL
	MinDurationSeconds int     `yaml:"min_duration_seconds"` // 结算最短耗时
	MaxDurationSeconds int     `yaml:"max_duration_seconds"` // 结算最长耗时
	VerifyEnabled      bool    `yaml:"verify_enabled"`       // 是否开启完整重放校验
	VerifyMode         string  `yaml:"verify_mode"`          // full | sample | rule
	SampleRate         float64 `yaml:"sample_rate"`          // sample 模式抽样比例 [0,1]
	DynamicKey         string  `yaml:"dynamic_key"`          // Redis 动态配置键
	// ConfigCacheSeconds 是 battle 服务本地缓存关卡配置的秒数，
	// 避免每场开局/结算都远程调用 config 服务。
	ConfigCacheSeconds int `yaml:"config_cache_seconds"`
}

// MetricsConfig Prometheus 指标端点配置。
type MetricsConfig struct {
	Addr string `yaml:"addr"`
}

// TracingConfig 链路追踪配置。
type TracingConfig struct {
	Enabled     bool    `yaml:"enabled"`
	Endpoint    string  `yaml:"endpoint"`
	SampleRatio float64 `yaml:"sample_ratio"`
	Insecure    bool    `yaml:"insecure"`
}

// RateLimitRule 是单条限流规则。
type RateLimitRule struct {
	PathPrefix    string `yaml:"path_prefix"`
	Dimension     string `yaml:"dimension"` // global | ip | player
	Limit         int    `yaml:"limit"`
	WindowSeconds int    `yaml:"window_seconds"`
	// Strategy 为 local 时使用进程内按 key 令牌桶，为 redis 时使用 Redis 滑动窗口。
	// 留空默认 redis，兼容既有配置。
	Strategy string `yaml:"strategy"`
}

// RateLimitConfig 分布式限流配置。
type RateLimitConfig struct {
	Enabled  bool `yaml:"enabled"`
	FailOpen bool `yaml:"fail_open"` // Redis 故障时是否放行
	// Mode 控制进程内令牌桶与 Redis 限流的组合：
	// hybrid（默认）= 本地 + Redis，local = 仅本地，redis = 仅 Redis。
	Mode       string          `yaml:"mode"`
	LocalRPS   float64         `yaml:"local_rps"`   // 进程级令牌桶速率，0 时默认 200
	LocalBurst int             `yaml:"local_burst"` // 进程级令牌桶突发，0 时默认 400
	Rules      []RateLimitRule `yaml:"rules"`
}

// CacheConfig 控制读缓存 TTL。余额等强一致数据仍以 wallet 账本为准，
// 这里只影响资料/邮件等允许秒级最终一致的读模型。
type CacheConfig struct {
	ProfileTTLSeconds int `yaml:"profile_ttl_seconds"`
	MailTTLSeconds    int `yaml:"mail_ttl_seconds"`
	LocalTTLSeconds   int `yaml:"local_ttl_seconds"`
}

// OutboxConfig 控制本地消息表 relay 的轮询节奏。
type OutboxConfig struct {
	PollIntervalMs int `yaml:"poll_interval_ms"`
	BatchSize      int `yaml:"batch_size"`
}

// CircuitBreakerConfig 熔断配置。
type CircuitBreakerConfig struct {
	Enabled         bool    `yaml:"enabled"`
	MaxRequests     uint32  `yaml:"max_requests"`
	IntervalSeconds int     `yaml:"interval_seconds"`
	TimeoutSeconds  int     `yaml:"timeout_seconds"`
	FailureRatio    float64 `yaml:"failure_ratio"`
	MinRequests     uint32  `yaml:"min_requests"`
}

// RiskConfig 风控配置。
type RiskConfig struct {
	Enabled    bool   `yaml:"enabled"`
	AdminToken string `yaml:"admin_token"`
}

// PaymentConfig 支付渠道配置。
type PaymentConfig struct {
	Channel    string `yaml:"channel"`     // 目前支持 mock
	MockSecret string `yaml:"mock_secret"` // Mock 渠道验签密钥
}

// Config 是所有服务共用的配置结构。
type Config struct {
	Env            string               `yaml:"env"`       // 环境标识，用于 etcd 前缀隔离
	Region         string               `yaml:"region"`    // 玩家归属区域，写入 JWT 供多 Region 路由
	Service        string               `yaml:"service"`   // 服务名
	GRPCAddr       string               `yaml:"grpc_addr"` // 本服务监听地址
	HTTPAddr       string               `yaml:"http_addr"` // 网关监听地址（仅 gateway 使用）
	Etcd           EtcdConfig           `yaml:"etcd"`
	MySQL          MySQLConfig          `yaml:"mysql"`
	Redis          RedisConfig          `yaml:"redis"`
	NATS           NATSConfig           `yaml:"nats"`
	JWT            JWTConfig            `yaml:"jwt"`
	Log            LogConfig            `yaml:"log"`
	Battle         BattleConfig         `yaml:"battle"`
	Metrics        MetricsConfig        `yaml:"metrics"`
	Tracing        TracingConfig        `yaml:"tracing"`
	RateLimit      RateLimitConfig      `yaml:"ratelimit"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuitbreaker"`
	Risk           RiskConfig           `yaml:"risk"`
	Payment        PaymentConfig        `yaml:"payment"`
	Cache          CacheConfig          `yaml:"cache"`
	Outbox         OutboxConfig         `yaml:"outbox"`
}

// Load 从 YAML 文件加载配置，并展开其中的环境变量占位符。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal([]byte(expand(string(raw))), &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// expand 展开配置中的环境变量占位符，支持 ${VAR} 与带默认值的 ${VAR:-default}。
// 在未设置环境变量时回退到默认值，使同一份配置既能在本地直接运行，
// 也能在容器/集群中通过环境变量覆盖连接地址与密钥。
func expand(s string) string {
	return os.Expand(s, func(key string) string {
		name, def, hasDef := strings.Cut(key, ":-")
		if v, ok := os.LookupEnv(name); ok && v != "" {
			return v
		}
		if hasDef {
			return def
		}
		return ""
	})
}
