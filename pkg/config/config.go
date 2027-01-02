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
	// GlobalDSN 是跨 keyspace 服务访问 global keyspace 的附加连接串。
	// mail 同时访问 player_sharded（mail/player_mail/global_mail_claim）与
	// global（global_mail/announcement）；为空时回退复用 DSN（本地单库）。
	GlobalDSN string `yaml:"global_dsn"`
	// ReadDSN 是只读副本 DSN。非空时 gorm dbresolver 会把非事务读路由到副本，
	// 强一致写与事务仍走主库；为空时读写同库，兼容本地开发。
	ReadDSN     string `yaml:"read_dsn"`
	MaxOpen     int    `yaml:"max_open"`
	MaxIdle     int    `yaml:"max_idle"`
	MaxLifetime int    `yaml:"max_lifetime"` // 连接最长存活秒数
	// ConnMaxIdleTimeSeconds 控制空闲连接最长保留时间（秒），0 表示沿用驱动默认行为。
	ConnMaxIdleTimeSeconds int `yaml:"conn_max_idle_time_seconds"`
	// AutoMigrate 控制服务启动时是否执行 gorm AutoMigrate。
	// 线上 schema 唯一真源是 deploy/sql/migrations 与 schema/*.sql，AutoMigrate 仅用于本地开发与单测；
	// 未配置时默认 false，避免生产漏配时启动执行隐式 DDL，本地配置需显式 auto_migrate: true。
	AutoMigrate *bool `yaml:"auto_migrate"`
	// OutboxTable 是本地消息表表名，默认 "outbox_event"。
	// Vitess 下列连接以玩家分片 keyspace 为默认库时，可配置为限定表名
	// "global.outbox_event"，让 outbox 落到未分片 keyspace。
	OutboxTable string `yaml:"outbox_table"`
}

// AutoMigrateEnabled 返回启动时是否执行自动迁移，未配置时默认关闭。
func (c MySQLConfig) AutoMigrateEnabled() bool {
	return c.AutoMigrate != nil && *c.AutoMigrate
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
	// 以下连接池与超时字段为 0 时沿用 go-redis 默认值：
	// pool_size 是单实例/每个 Sentinel 节点连接池上限，Cluster 模式下按节点生效；
	// min_idle_conns 保持最小空闲连接数，避免流量突增时大量建连；
	// dial_timeout_ms / read_timeout_ms / write_timeout_ms 统一约束建连与读写耗时。
	PoolSize       int `yaml:"pool_size"`
	MinIdleConns   int `yaml:"min_idle_conns"`
	DialTimeoutMS  int `yaml:"dial_timeout_ms"`
	ReadTimeoutMS  int `yaml:"read_timeout_ms"`
	WriteTimeoutMS int `yaml:"write_timeout_ms"`
}

// RPCConfig 配置下游 gRPC 调用的分级超时。
//
// 调用方未显式设置 deadline 时，统一按方法级覆盖 > 调用层 tier > default_timeout_ms 解析；
// 各字段为 0 时由 pkg/grpcx 填充安全默认值（default/heavy=5s、fast=1s、normal=3s）。
type RPCConfig struct {
	DefaultTimeoutMS int            `yaml:"default_timeout_ms"`
	FastTimeoutMS    int            `yaml:"fast_timeout_ms"`
	NormalTimeoutMS  int            `yaml:"normal_timeout_ms"`
	HeavyTimeoutMS   int            `yaml:"heavy_timeout_ms"`
	MethodTimeoutsMS map[string]int `yaml:"method_timeouts_ms"`
}

// NATSConfig 消息队列配置。
type NATSConfig struct {
	URL    string `yaml:"url"`
	Stream string `yaml:"stream"`
}

// MQConfig 消息中间件选型配置。
//
// 本地默认使用 NATS（轻量、JetStream 即可满足开发冒烟）；生产切换到 Kafka，
// 以获得更高吞吐、分区顺序与跨 Region 复制能力。业务代码只依赖 pkg/broker 抽象，
// 因此切换驱动不需要改动业务逻辑。
type MQConfig struct {
	Driver      string   `yaml:"driver"`       // nats（默认）| kafka
	Brokers     []string `yaml:"brokers"`      // Kafka broker 列表
	TopicPrefix string   `yaml:"topic_prefix"` // Kafka topic 前缀，默认 "ngame."
	GroupPrefix string   `yaml:"group_prefix"` // Kafka 消费组前缀，默认 "ngame-"
}

// KafkaConfig Kafka 生产者/消费者可靠性配置。
type KafkaConfig struct {
	RequiredAcks string `yaml:"required_acks"` // all（默认）| leader | none
	Compression  string `yaml:"compression"`   // snappy（默认）| gzip | lz4 | zstd | none
	SASLUsername string `yaml:"sasl_username"`
	SASLPassword string `yaml:"sasl_password"`
	TLSEnabled   bool   `yaml:"tls_enabled"`
}

// ClickHouseConfig ClickHouse 分析库配置。
//
// Enabled=false 时 analytics 服务不建立连接，不影响战斗等主链路。
type ClickHouseConfig struct {
	Enabled         bool     `yaml:"enabled"`
	Addrs           []string `yaml:"addrs"`
	Database        string   `yaml:"database"`
	Username        string   `yaml:"username"`
	Password        string   `yaml:"password"`
	BatchSize       int      `yaml:"batch_size"`
	FlushIntervalMs int      `yaml:"flush_interval_ms"`
}

// RetentionConfig 控制后台分批清理任务的数据保留时长。
//
// 所有值默认 0 表示不清理，避免误删审计/幂等依据数据；启用前应先确认已归档。
// outbox_published_hours 仅清理已投递成功的 outbox 记录。
type RetentionConfig struct {
	OutboxPublishedHours int `yaml:"outbox_published_hours"`
	BattleRecordDays     int `yaml:"battle_record_days"`
	RiskEventDays        int `yaml:"risk_event_days"`
	PaymentCallbackDays  int `yaml:"payment_callback_days"`
	// LedgerDays 清理 wallet gold_ledger 的保留天数。账本是幂等去重依据，
	// 过短会重新放行历史业务键，因此必须大于业务幂等窗口并先归档。
	LedgerDays int `yaml:"ledger_days"`
	// GlobalMailClaimDays 清理已过期全服邮件领取/已读状态的保留天数。
	// 只有 global_mail.expire_at 非 0 且早于 now-保留天数的记录才会被清理；
	// 未过期或永不过期邮件的领取状态绝不删除，避免玩家重复领取/已读状态丢失。
	// 0 表示禁用清理，默认关闭避免误删幂等依据。
	GlobalMailClaimDays int `yaml:"global_mail_claim_days"`
}

// MailConfig 控制邮件发放策略。
type MailConfig struct {
	// AsyncItemGrant 为 true 时领取邮件的道具通过 inventory.grant_requested 事件
	// 异步发放，由 inventory 消费端以 biz_id=mail:<id> 幂等落库，降低领取同步链路耗时。
	AsyncItemGrant bool `yaml:"async_item_grant"`
}

// JWTConfig 令牌配置。
type JWTConfig struct {
	Secret      string `yaml:"secret"`
	ExpireHours int    `yaml:"expire_hours"`
	// EnforceSessionVersion 开启后网关校验 JWT sv 与账号 session_version 是否一致，
	// 并在账号封禁时拒绝请求；account/Redis 不可用时按 fail-open 放行并打点。
	EnforceSessionVersion bool `yaml:"enforce_session_version"`
	// SessionLocalTTLSeconds / SessionRedisTTLSeconds 是会话校验本地与 Redis 缓存 TTL。
	// 未配置时默认 5s / 30s：登出后本实例立即失效，其他实例最多延迟本地 TTL。
	SessionLocalTTLSeconds int `yaml:"session_local_ttl_seconds"`
	SessionRedisTTLSeconds int `yaml:"session_redis_ttl_seconds"`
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
	// StrictUnlock 为 true 时，player 服务不可用将拒绝开局（fail-closed）；
	// 默认 false（fail-open 并记录指标），避免玩家进度服务抖动导致核心玩法不可用。
	StrictUnlock bool `yaml:"strict_unlock"`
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

// OutboxConfig 控制本地消息表 relay 的轮询节奏与两阶段租约参数。
type OutboxConfig struct {
	PollIntervalMs int `yaml:"poll_interval_ms"`
	BatchSize      int `yaml:"batch_size"`
	// LeaseSeconds 是两阶段 relay 抢占记录后的租约时长，默认 30 秒；
	// 进程崩溃后最多等待该时长由其他副本接管重投。
	LeaseSeconds int `yaml:"lease_seconds"`
	// Concurrency 是单批事务外发布 worker 数，默认 1；同一 partition_key 固定走同一 worker 保序。
	Concurrency int `yaml:"concurrency"`
	// TwoPhase 控制是否启用“短事务抢占 → 事务外发布 → 短事务确认”的新 relay 路径，
	// 未配置时默认启用；显式 false 可回滚到旧版单事务 relay（兼容开关）。
	TwoPhase *bool `yaml:"two_phase"`
}

// TwoPhaseEnabled 返回是否启用两阶段 relay，未配置时默认启用。
func (c OutboxConfig) TwoPhaseEnabled() bool {
	return c.TwoPhase == nil || *c.TwoPhase
}

// ShopConfig 控制虚拟商店订单补偿与限购缓存。
//
// 订单补偿由各 shop 副本后台循环扫描：created 超时未扣款关闭，charged 超时未发货重试发货；
// 多副本通过 SKIP LOCKED 或条件更新抢占，不会重复发货（发货接口本身也按 biz_id 幂等）。
type ShopConfig struct {
	CreatedTimeoutSeconds int `yaml:"created_timeout_seconds"`     // 未支付订单关闭超时，默认 300s
	ChargedTimeoutSeconds int `yaml:"charged_timeout_seconds"`     // 已扣款未发货补偿阈值，默认 30s
	CompensateIntervalSec int `yaml:"compensate_interval_seconds"` // 补偿扫描间隔，默认 10s
	CompensateBatchSize   int `yaml:"compensate_batch_size"`       // 单次扫描条数，默认 100
	CompensateMaxRetries  int `yaml:"compensate_max_retries"`      // 最大补偿次数，默认 5
	LimitCacheSeconds     int `yaml:"limit_cache_seconds"`         // 剩余限购本地缓存秒数，默认 2s
}

// SocialConfig 控制好友互赠、公会捐献、聊天、助战与 Boss 等社交策略。
//
// 社交为非核心链路，所有限额与词表都放在服务端配置，避免客户端伪造数量；
// 未配置时由 social 服务填充安全默认值，生产可通过配置调整而无需发版。
type SocialConfig struct {
	// 好友与体力互赠。
	FriendMaxCount              int   `yaml:"friend_max_count"`
	FriendRequestDailyLimit     int   `yaml:"friend_request_daily_limit"`
	FriendGiftAmount            int64 `yaml:"friend_gift_amount"`
	FriendGiftDailySendLimit    int   `yaml:"friend_gift_daily_send_limit"`
	FriendGiftDailyReceiveLimit int   `yaml:"friend_gift_daily_receive_limit"`

	// 公会。
	GuildMaxMembers         int   `yaml:"guild_max_members"`
	GuildDonateGold         int64 `yaml:"guild_donate_gold"`
	GuildDonateExp          int64 `yaml:"guild_donate_exp"`
	GuildDonateContribution int64 `yaml:"guild_donate_contribution"`
	GuildExpPerLevel        int64 `yaml:"guild_exp_per_level"`

	// 聊天短轮询与治理。
	ChatMaxLength          int      `yaml:"chat_max_length"`
	ChatRateLimitPerMinute int      `yaml:"chat_rate_limit_per_minute"`
	ChatRecentCacheSize    int      `yaml:"chat_recent_cache_size"`
	ChatRetentionDays      int      `yaml:"chat_retention_days"`
	ChatSensitiveWords     []string `yaml:"chat_sensitive_words"`

	// 助战与 Boss。
	AssistDefaultDailyLimit   int `yaml:"assist_default_daily_limit"`
	BossSettleIntervalSeconds int `yaml:"boss_settle_interval_seconds"`
	BossChallengeDailyLimit   int `yaml:"boss_challenge_daily_limit"`
	BossRankSize              int `yaml:"boss_rank_size"`
}

// ArenaConfig 控制异步竞技场默认积分规则、每日次数、后台结算节奏与反作弊阈值。
//
// 积分与次数在赛季创建时固化到 arena_season，这里提供管理端未显式传参时的默认值；
// 反作弊阈值用于识别异常胜率与短时击破并发布 risk.event，不直接封禁玩家。
type ArenaConfig struct {
	// SettlementIntervalSeconds 是后台扫描到期赛季的周期，默认 5 秒。
	SettlementIntervalSeconds int `yaml:"settlement_interval_seconds"`
	// SettlementLockTTLSeconds 是赛季结算分布式锁 TTL，默认 30 秒。
	SettlementLockTTLSeconds int `yaml:"settlement_lock_ttl_seconds"`
	// 以下为赛季默认参数，与产品默认规则一致：胜 +20 / 败 -10 / 防守成功 +5 每日上限 50。
	DefaultDailyChallenges     int32 `yaml:"default_daily_challenges"`
	DefaultWinPoints           int32 `yaml:"default_win_points"`
	DefaultLosePoints          int32 `yaml:"default_lose_points"`
	DefaultDefenseWinPoints    int32 `yaml:"default_defense_win_points"`
	DefaultDefenseDailyCap     int32 `yaml:"default_defense_daily_cap"`
	InitialRating              int32 `yaml:"initial_rating"`
	OpponentCount              int32 `yaml:"opponent_count"`
	LeaderboardSize            int32 `yaml:"leaderboard_size"`
	TowerHPBase                int64 `yaml:"tower_hp_base"`
	TowerHPPerLevel            int64 `yaml:"tower_hp_per_level"`
	DeployCooldownTicks        int32 `yaml:"deploy_cooldown_ticks"`
	DefenderSkillIntervalTicks int32 `yaml:"defender_skill_interval_ticks"`
	UnitMaxAlive               int32 `yaml:"unit_max_alive"`
	UnitAttackIntervalTicks    int32 `yaml:"unit_attack_interval_ticks"`
	UnitAttackRange            int64 `yaml:"unit_attack_range"`
	// 反作弊：短时击破（Ticks <= AnomalyFastWinTicks）或样本数达标且胜率超过阈值时告警。
	AnomalyMinSamples     int32 `yaml:"anomaly_min_samples"`
	AnomalyWinRatePercent int32 `yaml:"anomaly_win_rate_percent"`
	AnomalyFastWinTicks   int32 `yaml:"anomaly_fast_win_ticks"`
}

// PresenceConfig 控制在线心跳与统计聚合。
//
// 在线状态落在 Redis 分片 ZSET，聚合任务周期性生成快照；
// 心跳 TTL 应大于等于心跳周期的 2~3 倍，容忍客户端短暂网络抖动或丢包。
type PresenceConfig struct {
	HeartbeatTTLSeconds      int      `yaml:"heartbeat_ttl_seconds"`      // 默认 90s
	ShardCount               int      `yaml:"shard_count"`                // 默认 64
	AggregateIntervalSeconds int      `yaml:"aggregate_interval_seconds"` // 默认 5s
	SnapshotRefreshSeconds   int      `yaml:"snapshot_refresh_seconds"`   // 本地缓存刷新间隔，默认 2s
	SnapshotTTLSeconds       int      `yaml:"snapshot_ttl_seconds"`       // 快照 key 兜底 TTL，默认 3600s
	DefaultRegion            string   `yaml:"default_region"`             // JWT 无 Region 或非法时的回退值
	Regions                  []string `yaml:"regions"`                    // 当前 Redis 集群内需要统计的 Region 列表
}

// RankConfig 控制排行榜赛季写入上限与后台结算节奏。
//
// 分数上限用于拦截异常成绩：超出上限的 verified 事件不写入榜单，
// 而是记录 rank_score_anomaly 风控事件并打点，等待人工/风控排查。
type RankConfig struct {
	// SettlementIntervalSeconds 是后台扫描到期赛季的周期，默认 5s。
	SettlementIntervalSeconds int `yaml:"settlement_interval_seconds"`
	// SettlementLockTTLSeconds 是赛季结算分布式锁 TTL，默认 30s；
	// 进程崩溃后最多等待该时长由其他副本接管重试。
	SettlementLockTTLSeconds int `yaml:"settlement_lock_ttl_seconds"`
	// ConfigRefreshSeconds 是多副本间赛季配置缓存刷新周期，默认 10s。
	ConfigRefreshSeconds int `yaml:"config_refresh_seconds"`
	// MaxStarsPerStage 是单场战斗允许的最大星级，默认 3。
	MaxStarsPerStage int `yaml:"max_stars_per_stage"`
	// MaxStageScore 是单关榜允许的最大分数，默认 3_000_000。
	MaxStageScore int `yaml:"max_stage_score"`
	// MaxTotalStars 是总星级榜允许的最大累计星级，默认 1_000_000。
	MaxTotalStars int `yaml:"max_total_stars"`
}

// ReconcileConfig 控制后台数据一致性对账任务。
//
// GlobalDSN 为空时对账任务复用 mysql.dsn；Vitess 部署下 payment_order 位于
// global keyspace，可单独配置 global_dsn 让跨 keyspace 检查分别走对应连接。
type ReconcileConfig struct {
	IntervalSeconds int    `yaml:"interval_seconds"` // 0 表示只运行一次
	BatchSize       int    `yaml:"batch_size"`       // 分页/抽样批次大小
	SampleLimit     int    `yaml:"sample_limit"`     // 每类不一致最多输出多少条样本
	GlobalDSN       string `yaml:"global_dsn"`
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

// AdminApprovalConfig 控制管理端大额操作审批阈值与强制审批范围。
//
// 阈值使用严格大于判断；阈值为 0 时由 admin 服务填充安全默认值。
// RefundAlways/ConfigChangeAlways 使用指针以区分“未配置（默认开启）”与显式关闭。
type AdminApprovalConfig struct {
	GrantGoldThreshold    int64 `yaml:"grant_gold_threshold"`
	GrantDiamondThreshold int64 `yaml:"grant_diamond_threshold"`
	GrantExpThreshold     int64 `yaml:"grant_exp_threshold"`
	GrantItemThreshold    int64 `yaml:"grant_item_threshold"`
	RefundAlways          *bool `yaml:"refund_always"`
	ConfigChangeAlways    *bool `yaml:"config_change_always"`
}

// AdminConfig 控制管理员会话、初始管理员与审批策略。
type AdminConfig struct {
	// SessionTTLHours 是管理员会话默认有效期，默认 8 小时。
	SessionTTLHours int                 `yaml:"session_ttl_hours"`
	Approval        AdminApprovalConfig `yaml:"approval"`
	// BootstrapUsername / BootstrapPassword 仅在首次启动时创建 super_admin；
	// 账号已存在时跳过，不会覆盖后续修改的密码。生产环境应通过环境变量注入密码。
	BootstrapUsername string `yaml:"bootstrap_username"`
	BootstrapPassword string `yaml:"bootstrap_password"`
}

// AccountSecurityConfig 控制账号密码登录的失败计数与临时锁定策略。
//
// 锁定仅作用于 Redis 计数（key 使用用户名哈希避免明文落库/泄露），
// Redis 故障默认 fail-open 放行并打点，避免缓存故障导致全站无法登录；
// 仅在高安全场景下显式设置 RedisFailClosed=true 才按故障拒绝登录。
type AccountSecurityConfig struct {
	MaxFailures       int  `yaml:"max_failures"`        // 窗口内允许的失败次数，达到后锁定，默认 5
	FailWindowSeconds int  `yaml:"fail_window_seconds"` // 失败计数窗口秒数，默认 600
	LockSeconds       int  `yaml:"lock_seconds"`        // 锁定时长秒数，默认 900
	RedisFailClosed   bool `yaml:"redis_fail_closed"`   // Redis 异常时是否拒绝登录，默认 false（fail-open）
}

// VersionGovernanceConfig 控制网关客户端版本强更校验与功能开关缓存。
//
// Enabled 关闭时不拦截任何请求；StrictHeader 控制缺失 X-Client-Version 头时
// 是否拦截，默认 false 兼容旧客户端灰度；缓存 TTL 使用短周期，配置发布后最多延迟一个周期生效。
type VersionGovernanceConfig struct {
	Enabled                   bool `yaml:"enabled"`
	StrictHeader              bool `yaml:"strict_header"`
	ClientVersionCacheSeconds int  `yaml:"client_version_cache_seconds"`
	FeatureFlagCacheSeconds   int  `yaml:"feature_flag_cache_seconds"`
}

// ConfigServiceConfig 控制 config 服务多副本热刷新节奏。
type ConfigServiceConfig struct {
	// ReloadIntervalSeconds 为轮询 config_release 的周期，默认 2 秒。
	ReloadIntervalSeconds int `yaml:"reload_interval_seconds"`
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
	Env               string                  `yaml:"env"`       // 环境标识，用于 etcd 前缀隔离
	Region            string                  `yaml:"region"`    // 玩家归属区域，写入 JWT 供多 Region 路由
	Service           string                  `yaml:"service"`   // 服务名
	GRPCAddr          string                  `yaml:"grpc_addr"` // 本服务监听地址
	HTTPAddr          string                  `yaml:"http_addr"` // 网关监听地址（仅 gateway 使用）
	Etcd              EtcdConfig              `yaml:"etcd"`
	MySQL             MySQLConfig             `yaml:"mysql"`
	Redis             RedisConfig             `yaml:"redis"`
	RPC               RPCConfig               `yaml:"rpc"`
	NATS              NATSConfig              `yaml:"nats"`
	MQ                MQConfig                `yaml:"mq"`
	Kafka             KafkaConfig             `yaml:"kafka"`
	ClickHouse        ClickHouseConfig        `yaml:"clickhouse"`
	Retention         RetentionConfig         `yaml:"retention"`
	Mail              MailConfig              `yaml:"mail"`
	JWT               JWTConfig               `yaml:"jwt"`
	Log               LogConfig               `yaml:"log"`
	Battle            BattleConfig            `yaml:"battle"`
	Metrics           MetricsConfig           `yaml:"metrics"`
	Tracing           TracingConfig           `yaml:"tracing"`
	RateLimit         RateLimitConfig         `yaml:"ratelimit"`
	CircuitBreaker    CircuitBreakerConfig    `yaml:"circuitbreaker"`
	Risk              RiskConfig              `yaml:"risk"`
	Payment           PaymentConfig           `yaml:"payment"`
	Cache             CacheConfig             `yaml:"cache"`
	Outbox            OutboxConfig            `yaml:"outbox"`
	Reconcile         ReconcileConfig         `yaml:"reconcile"`
	Presence          PresenceConfig          `yaml:"presence"`
	Shop              ShopConfig              `yaml:"shop"`
	Social            SocialConfig            `yaml:"social"`
	Arena             ArenaConfig             `yaml:"arena"`
	Rank              RankConfig              `yaml:"rank"`
	Admin             AdminConfig             `yaml:"admin"`
	AccountSecurity   AccountSecurityConfig   `yaml:"account_security"`
	VersionGovernance VersionGovernanceConfig `yaml:"version_governance"`
	ConfigService     ConfigServiceConfig     `yaml:"config_service"`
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
