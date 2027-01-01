// Package metrics 统一定义并暴露 Prometheus 指标。
//
// 所有服务共用同一组指标定义，通过标签区分服务/接口/结果。
// 指标在包初始化时注册到默认 Registry，服务只需启动 metrics HTTP 端点。
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

var (
	// HTTPRequestsTotal 统计网关 HTTP 请求数。
	HTTPRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total number of HTTP requests.",
	}, []string{"service", "method", "path", "code"})

	// HTTPDuration 统计网关 HTTP 请求耗时。
	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"service", "method", "path"})

	// GRPCRequestsTotal 统计内部 gRPC 调用数。
	GRPCRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "grpc_requests_total",
		Help: "Total number of gRPC requests.",
	}, []string{"method", "code"})

	// GRPCDuration 统计内部 gRPC 调用耗时。
	GRPCDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "grpc_request_duration_seconds",
		Help:    "gRPC request latency in seconds.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method"})

	// BattleSettleTotal 统计战斗结算结果，按校验模式区分。
	BattleSettleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "battle_settle_total",
		Help: "Total battle settlements by verify mode and result.",
	}, []string{"mode", "result"})

	// BattleVerifyDuration 统计服务端重放校验耗时。
	BattleVerifyDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "battle_verify_duration_seconds",
		Help:    "Battle replay verification latency in seconds.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 2},
	})

	// NATSConsumedTotal 统计 NATS 消息消费结果。
	NATSConsumedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "nats_consumed_total",
		Help: "Total NATS messages consumed by subject and result.",
	}, []string{"subject", "result"})

	// MQConsumedTotal 统计消息消费结果，兼容 NATS 与 Kafka 两种驱动。
	MQConsumedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mq_consumed_total",
		Help: "Total messages consumed by driver, subject and result.",
	}, []string{"driver", "subject", "result"})

	// MQConsumeDuration 统计单条消息业务处理耗时，便于发现慢消费与分区阻塞。
	MQConsumeDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mq_consume_duration_seconds",
		Help:    "Message handler duration in seconds by driver, subject and result.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5},
	}, []string{"driver", "subject", "result"})

	// MQPublishedTotal 统计消息发布结果，用于发现 Broker 抖动。
	MQPublishedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mq_published_total",
		Help: "Total messages published by driver, subject and result.",
	}, []string{"driver", "subject", "result"})

	// MQConsumeDuration 与 MQPublishDuration 分开，避免发布同步等待与消费处理混淆。
	MQPublishDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mq_publish_duration_seconds",
		Help:    "Message publish duration in seconds by driver and subject.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5},
	}, []string{"driver", "subject"})

	// OutboxRelayFailedTotal 统计 outbox 单条事件发布失败次数。
	OutboxRelayFailedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_relay_failed_total",
		Help: "Total outbox events that failed to publish.",
	}, []string{"subject"})

	// OutboxRelayLag 统计事件从写入 outbox 到成功发布的延迟。
	// 该延迟包含消费积压等待时间，比单次发布耗时更适合做积压告警。
	OutboxRelayLag = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "outbox_relay_lag_seconds",
		Help:    "Latency from outbox event creation to successful publish in seconds.",
		Buckets: []float64{0.05, 0.1, 0.5, 1, 5, 15, 60, 300},
	}, []string{"subject"})

	// OutboxBatchDuration 统计单批 outbox relay 用时（含事务与发布）。
	OutboxBatchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "outbox_relay_batch_duration_seconds",
		Help:    "Duration of one outbox relay batch in seconds.",
		Buckets: []float64{0.002, 0.01, 0.05, 0.1, 0.5, 1, 5},
	})

	// OutboxPendingEvents 是最近一次 relay 轮询观察到的 pending 事件积压数量，
	// 用于剩余积压告警；持续增长通常表示下游不可用或发布速度不足。
	OutboxPendingEvents = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "outbox_pending_events",
		Help: "Number of pending outbox events observed by the latest relay poll.",
	})

	// ClickHouseRowsTotal 统计分析数据写入/丢弃行数，按表与结果区分。
	ClickHouseRowsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "clickhouse_rows_total",
		Help: "ClickHouse analytics rows by table and result (written|dropped|failed).",
	}, []string{"table", "result"})

	// ReconcileMismatches 是最近一次对账发现的不一致数量，按检查项区分。
	ReconcileMismatches = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "reconcile_mismatches",
		Help: "Number of data consistency mismatches found by the latest reconcile run.",
	}, []string{"check"})

	// ReconcileDuration 统计一次完整对账耗时。
	ReconcileDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "reconcile_duration_seconds",
		Help:    "Duration of one reconcile run in seconds.",
		Buckets: []float64{0.1, 0.5, 1, 5, 30, 120, 600},
	})

	// PresenceHeartbeatsTotal 统计在线心跳结果：ok / degraded（Redis 故障降级放行）。
	PresenceHeartbeatsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "presence_heartbeats_total",
		Help: "Total presence heartbeats by result (ok|degraded).",
	}, []string{"result"})

	// PresenceHeartbeatDuration 统计单次心跳写入耗时。
	PresenceHeartbeatDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "presence_heartbeat_duration_seconds",
		Help:    "Presence heartbeat latency in seconds.",
		Buckets: []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.05, 0.1, 0.5},
	})

	// PresenceOnlineCurrent 是快照中的当前在线人数，按 Region 区分。
	PresenceOnlineCurrent = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_online_current",
		Help: "Current online players from the latest presence snapshot.",
	}, []string{"region"})

	// PresenceOnlinePeak 是快照中的历史峰值在线人数，按 Region 区分。
	PresenceOnlinePeak = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_online_peak",
		Help: "Peak online players from the latest presence snapshot.",
	}, []string{"region"})

	// PresenceSnapshotStale 标记快照是否过期：1 表示过期或缺失，用于告警。
	PresenceSnapshotStale = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "presence_snapshot_stale",
		Help: "Whether the presence snapshot is stale or missing (1=stale, 0=fresh).",
	}, []string{"region"})

	// PresenceAggregateDuration 统计一次在线聚合耗时。
	PresenceAggregateDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "presence_aggregate_duration_seconds",
		Help:    "Duration of one presence aggregation run in seconds.",
		Buckets: []float64{0.005, 0.02, 0.05, 0.1, 0.5, 1, 5},
	})

	// PresenceAggregateFailures 统计聚合或快照读写失败次数。
	PresenceAggregateFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "presence_aggregate_failures_total",
		Help: "Total presence aggregate or snapshot read/write failures.",
	})

	// RateLimitRejectedTotal 统计限流拒绝数。
	RateLimitRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "ratelimit_rejected_total",
		Help: "Total requests rejected by rate limiter.",
	}, []string{"dimension"})

	// CircuitBreakerState 暴露熔断器状态：0=closed 1=half-open 2=open。
	CircuitBreakerState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "circuitbreaker_state",
		Help: "Circuit breaker state (0=closed, 1=half-open, 2=open).",
	}, []string{"target"})

	// RiskEventsTotal 统计风控事件。
	RiskEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "risk_events_total",
		Help: "Total risk events by type.",
	}, []string{"type"})

	// BattleUnlockChecksTotal 统计开局关卡解锁校验结果：
	// ok=已解锁，locked=未解锁拒绝，degraded=player 服务异常时按 fail-open 降级放行。
	BattleUnlockChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "battle_unlock_checks_total",
		Help: "Total battle stage unlock checks by result (ok|locked|degraded).",
	}, []string{"result"})

	// StageRewardClaimTotal 统计关卡奖励领取结果：
	// ok=首次发放成功，duplicate=重复领取幂等返回，rejected=条件不满足，failed=下游发放失败。
	StageRewardClaimTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "stage_reward_claim_total",
		Help: "Total stage reward claims by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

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

	// InventoryUseItemTotal 统计道具使用结果：
	// ok=成功，duplicate=幂等重放，rejected=数量不足/配置禁用等业务拒绝，failed=依赖异常。
	InventoryUseItemTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "inventory_use_item_total",
		Help: "Total inventory item use attempts by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// SigninTotal 统计每日签到结果：ok/duplicate/rejected/failed。
	SigninTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "player_signin_total",
		Help: "Total player sign-in attempts by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// QuestClaimTotal 统计任务领奖结果：ok/duplicate/rejected/failed。
	QuestClaimTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "player_quest_claim_total",
		Help: "Total player quest reward claims by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// AchievementClaimTotal 统计成就领奖结果：ok/duplicate/rejected/failed。
	AchievementClaimTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "player_achievement_claim_total",
		Help: "Total player achievement reward claims by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// GuideAdvanceTotal 统计新手引导推进结果：ok/duplicate/rejected/failed。
	GuideAdvanceTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "player_guide_advance_total",
		Help: "Total player guide advances by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// RetentionEventTotal 统计留存任务事件消费结果：ok/duplicate/failed，按 subject 区分。
	RetentionEventTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "player_retention_event_total",
		Help: "Total retention progress events consumed by subject and result (ok|duplicate|failed).",
	}, []string{"subject", "result"})

	// AdminActionsTotal 统计管理端写操作结果：action 为操作名，result 为 success/failed。
	AdminActionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "admin_actions_total",
		Help: "Total admin write actions by action and result (success|failed).",
	}, []string{"action", "result"})

	// AdminAuditWriteFailuresTotal 统计审计落库失败次数；审计失败不阻断业务但需告警排查。
	AdminAuditWriteFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "admin_audit_write_failures_total",
		Help: "Total failures while persisting admin audit logs.",
	})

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

	// SessionCheckTotal 统计网关会话校验结果：ok/mismatch/banned/fail_open。
	SessionCheckTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "gateway_session_check_total",
		Help: "Total gateway session checks by result (ok|mismatch|banned|fail_open).",
	}, []string{"result"})

	// RankUpdatesTotal 统计排行榜写入结果：
	// ok=成功写入，skipped=未通过校验/不在赛季范围，rejected=异常分数被拒，failed=Redis 异常。
	RankUpdatesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "rank_updates_total",
		Help: "Total rank score updates by result (ok|skipped|rejected|failed).",
	}, []string{"result"})

	// RankSettlementTotal 统计赛季结算任务结果：ok/failed。
	// 任一到期赛季结算失败都会增加 failed，可由告警持续观测重试情况。
	RankSettlementTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "rank_settlement_total",
		Help: "Total rank season settlement runs by result (ok|failed).",
	}, []string{"result"})

	// AccountLoginFailuresTotal 统计用户名密码登录失败次数（含未注册用户名，防枚举统一计数）。
	AccountLoginFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_failures_total",
		Help: "Total failed username/password login attempts.",
	})

	// AccountLoginLockedTotal 统计触发账号登录锁定的次数。
	AccountLoginLockedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_locked_total",
		Help: "Total times a username was temporarily locked after repeated login failures.",
	})

	// AccountLoginLockDependencyFailOpenTotal 统计登录锁定依赖（Redis）故障时降级放行的次数。
	AccountLoginLockDependencyFailOpenTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "account_login_lock_dependency_fail_open_total",
		Help: "Total login lock dependency failures that were fail-open allowed.",
	})

	// ClientVersionChecksTotal 统计网关客户端版本校验结果：ok/rejected/missing_header/degraded。
	ClientVersionChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "client_version_checks_total",
		Help: "Total gateway client version checks by result.",
	}, []string{"result"})

	// ClientVersionRejectsTotal 统计因版本过低/强更被拦截的次数，按平台区分。
	ClientVersionRejectsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "client_version_rejects_total",
		Help: "Total gateway requests rejected for outdated client version by platform.",
	}, []string{"platform"})

	// FeatureFlagChecksTotal 统计功能开关判定结果：enabled/disabled/degraded。
	FeatureFlagChecksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "feature_flag_checks_total",
		Help: "Total feature flag evaluations by result (enabled|disabled|degraded).",
	}, []string{"result"})

	// ===== 阶段三社交服务指标 =====

	// SocialFriendRequestsTotal 统计好友申请/处理结果，按动作与结果区分。
	SocialFriendRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_friend_requests_total",
		Help: "Total social friend request operations by action and result.",
	}, []string{"action", "result"})

	// SocialFriendGiftsTotal 统计体力互赠/领取结果。
	SocialFriendGiftsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_friend_gifts_total",
		Help: "Total social stamina gift operations by result (ok|duplicate|rejected|failed).",
	}, []string{"result"})

	// SocialGuildActionsTotal 统计公会操作结果，按动作区分。
	SocialGuildActionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_guild_actions_total",
		Help: "Total social guild actions by action and result.",
	}, []string{"action", "result"})

	// SocialChatMessagesTotal 统计聊天发送/治理结果，按频道与结果区分。
	SocialChatMessagesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_chat_messages_total",
		Help: "Total social chat operations by channel and result.",
	}, []string{"channel", "result"})

	// SocialChatRejectedTotal 统计聊天拒绝原因分布（mute|sensitive|rate_limit|invalid|dependency）。
	SocialChatRejectedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_chat_rejected_total",
		Help: "Total rejected social chat messages by reason.",
	}, []string{"reason"})

	// SocialAssistResolveTotal 统计助战解析结果。
	SocialAssistResolveTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_assist_resolve_total",
		Help: "Total assist resolution requests by result.",
	}, []string{"result"})

	// SocialBossDamageTotal 统计 Boss 伤害事件处理结果。
	SocialBossDamageTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_boss_damage_total",
		Help: "Total boss damage event processing by result.",
	}, []string{"result"})

	// SocialBossSettleTotal 统计 Boss 结算任务结果。
	SocialBossSettleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_boss_settle_total",
		Help: "Total boss settlement runs by result (ok|duplicate|failed).",
	}, []string{"result"})

	// SocialBossRewardTotal 统计 Boss 奖励发放结果。
	SocialBossRewardTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_boss_reward_total",
		Help: "Total boss reward grants by result.",
	}, []string{"result"})

	// ===== 阶段三异步竞技场指标 =====

	// ArenaChallengesTotal 统计挑战开局结果，按结果区分。
	ArenaChallengesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_challenges_total",
		Help: "Total arena challenge starts by result (ok|rejected|failed).",
	}, []string{"result"})

	// ArenaSettledTotal 统计竞技场结算事件处理结果，按结果区分。
	ArenaSettledTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_settled_total",
		Help: "Total arena challenge settlement events by result (ok|duplicate|failed|rejected).",
	}, []string{"result"})

	// ArenaDefenseTotal 统计防守阵容保存结果。
	ArenaDefenseTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_defense_total",
		Help: "Total arena defense save operations by result (ok|rejected|failed).",
	}, []string{"result"})

	// ArenaSeasonSettleTotal 统计赛季结算任务结果。
	ArenaSeasonSettleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_season_settle_total",
		Help: "Total arena season settlement runs by result (ok|duplicate|failed).",
	}, []string{"result"})

	// ArenaSeasonRewardTotal 统计赛季奖励发放结果。
	ArenaSeasonRewardTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_season_reward_total",
		Help: "Total arena season reward grants by result (ok|failed).",
	}, []string{"result"})

	// ArenaRiskEventsTotal 统计竞技场异常行为告警次数，按类型区分。
	ArenaRiskEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_risk_events_total",
		Help: "Total arena risk events published by type (fast_win|high_win_rate|publish_failed).",
	}, []string{"type"})

	// ArenaDependencyDegradedTotal 统计竞技场依赖异常降级次数。
	ArenaDependencyDegradedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "arena_dependency_degraded_total",
		Help: "Total arena dependency failures handled by degradation.",
	}, []string{"dependency"})

	// SocialDependencyDegradedTotal 统计社交依赖异常时的降级次数。
	SocialDependencyDegradedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_dependency_degraded_total",
		Help: "Total social dependency failures handled by degradation.",
	}, []string{"dependency"})
)

// Handler 返回 Prometheus 抓取处理器。
func Handler() http.Handler {
	return promhttp.Handler()
}

// Serve 在 addr 上启动 metrics HTTP 服务，并在 ctx 结束时优雅关闭。
// addr 为空时不做任何事。
func Serve(ctx context.Context, addr string, logger *zap.Logger) {
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", Handler())
	// metrics 端点也给短超时，避免异常连接长期占用抓取端口。
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() {
		logger.Info("metrics server started", zap.String("addr", addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("metrics server", zap.Error(err))
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
}
