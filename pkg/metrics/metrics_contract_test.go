package metrics

import (
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// metricContractItem 描述一个导出指标必须保持的名称、帮助文本与标签集合。
type metricContractItem struct {
	name      string
	help      string
	labels    []string
	collector prometheus.Collector
}

// metricContract 锁定 OBS-1 拆分前后全部指标的导出变量名、Name、Help 与标签集合。
//
// 新增指标必须同步登记到本清单：这样评审时能显式看到新增了哪些标签，
// 并阻止误把 player_id / battle_id / 原始 path 等高基数字段放入指标标签。
var metricContract = []metricContractItem{
	{name: "account_login_failures_total", help: "Total failed username/password login attempts.", labels: []string{}, collector: AccountLoginFailuresTotal},
	{name: "account_login_lock_dependency_fail_open_total", help: "Total login lock dependency failures that were fail-open allowed.", labels: []string{}, collector: AccountLoginLockDependencyFailOpenTotal},
	{name: "account_login_locked_total", help: "Total times a username was temporarily locked after repeated login failures.", labels: []string{}, collector: AccountLoginLockedTotal},
	{name: "player_achievement_claim_total", help: "Total player achievement reward claims by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: AchievementClaimTotal},
	{name: "admin_actions_total", help: "Total admin write actions by action and result (success|failed).", labels: []string{"action", "result"}, collector: AdminActionsTotal},
	{name: "admin_audit_write_failures_total", help: "Total failures while persisting admin audit logs.", labels: []string{}, collector: AdminAuditWriteFailuresTotal},
	{name: "announcement_list_total", help: "Total announcement list requests by result (ok|failed).", labels: []string{"result"}, collector: AnnouncementListTotal},
	{name: "app_worker_consecutive_failures", help: "Consecutive failed runs of an application background worker.", labels: []string{"worker"}, collector: AppWorkerConsecutiveFailures},
	{name: "app_worker_last_success_timestamp_seconds", help: "Unix timestamp of the last successful application worker run.", labels: []string{"worker"}, collector: AppWorkerLastSuccess},
	{name: "app_worker_running", help: "Whether an application background worker is still running (1|0).", labels: []string{"worker"}, collector: AppWorkerRunning},
	{name: "arena_challenges_total", help: "Total arena challenge starts by result (ok|rejected|failed).", labels: []string{"result"}, collector: ArenaChallengesTotal},
	{name: "arena_defense_total", help: "Total arena defense save operations by result (ok|rejected|failed).", labels: []string{"result"}, collector: ArenaDefenseTotal},
	{name: "arena_dependency_degraded_total", help: "Total arena dependency failures handled by degradation.", labels: []string{"dependency"}, collector: ArenaDependencyDegradedTotal},
	{name: "arena_risk_events_total", help: "Total arena risk events published by type (fast_win|high_win_rate|publish_failed).", labels: []string{"type"}, collector: ArenaRiskEventsTotal},
	{name: "arena_season_reward_total", help: "Total arena season reward grants by result (ok|failed).", labels: []string{"result"}, collector: ArenaSeasonRewardTotal},
	{name: "arena_season_settle_total", help: "Total arena season settlement runs by result (ok|duplicate|failed).", labels: []string{"result"}, collector: ArenaSeasonSettleTotal},
	{name: "arena_settled_total", help: "Total arena challenge settlement events by result (ok|duplicate|failed|rejected).", labels: []string{"result"}, collector: ArenaSettledTotal},
	{name: "battle_settle_total", help: "Total battle settlements by verify mode and result.", labels: []string{"mode", "result"}, collector: BattleSettleTotal},
	{name: "battle_unlock_checks_total", help: "Total battle stage unlock checks by result (ok|locked|degraded).", labels: []string{"result"}, collector: BattleUnlockChecksTotal},
	{name: "battle_verify_duration_seconds", help: "Battle replay verification latency in seconds.", labels: []string{}, collector: BattleVerifyDuration},
	{name: "circuitbreaker_state", help: "Circuit breaker state (0=closed, 1=half-open, 2=open).", labels: []string{"target"}, collector: CircuitBreakerState},
	{name: "clickhouse_rows_total", help: "ClickHouse analytics rows by table and result (written|dropped|failed).", labels: []string{"table", "result"}, collector: ClickHouseRowsTotal},
	{name: "client_version_checks_total", help: "Total gateway client version checks by result.", labels: []string{"result"}, collector: ClientVersionChecksTotal},
	{name: "client_version_rejects_total", help: "Total gateway requests rejected for outdated client version by platform.", labels: []string{"platform"}, collector: ClientVersionRejectsTotal},
	{name: "feature_flag_checks_total", help: "Total feature flag evaluations by result (enabled|disabled|degraded).", labels: []string{"result"}, collector: FeatureFlagChecksTotal},
	{name: "grpc_request_duration_seconds", help: "gRPC request latency in seconds.", labels: []string{"method"}, collector: GRPCDuration},
	{name: "grpc_requests_total", help: "Total number of gRPC requests.", labels: []string{"method", "code"}, collector: GRPCRequestsTotal},
	{name: "mail_global_claim_total", help: "Total global mail claims by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: GlobalMailClaimTotal},
	{name: "player_guide_advance_total", help: "Total player guide advances by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: GuideAdvanceTotal},
	{name: "http_request_duration_seconds", help: "HTTP request latency in seconds.", labels: []string{"service", "method", "path"}, collector: HTTPDuration},
	{name: "http_requests_total", help: "Total number of HTTP requests.", labels: []string{"service", "method", "path", "code"}, collector: HTTPRequestsTotal},
	{name: "inventory_use_item_total", help: "Total inventory item use attempts by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: InventoryUseItemTotal},
	{name: "mq_consume_duration_seconds", help: "Message handler duration in seconds by driver, subject and result.", labels: []string{"driver", "subject", "result"}, collector: MQConsumeDuration},
	{name: "mq_consumed_total", help: "Total messages consumed by driver, subject and result.", labels: []string{"driver", "subject", "result"}, collector: MQConsumedTotal},
	{name: "mq_publish_duration_seconds", help: "Message publish duration in seconds by driver and subject.", labels: []string{"driver", "subject"}, collector: MQPublishDuration},
	{name: "mq_published_total", help: "Total messages published by driver, subject and result.", labels: []string{"driver", "subject", "result"}, collector: MQPublishedTotal},
	{name: "nats_consumed_total", help: "Total NATS messages consumed by subject and result.", labels: []string{"subject", "result"}, collector: NATSConsumedTotal},
	{name: "outbox_relay_batch_duration_seconds", help: "Duration of one outbox relay batch in seconds.", labels: []string{}, collector: OutboxBatchDuration},
	{name: "outbox_pending_events", help: "Number of pending outbox events observed by the latest relay poll.", labels: []string{}, collector: OutboxPendingEvents},
	{name: "outbox_relay_failed_total", help: "Total outbox events that failed to publish.", labels: []string{"subject"}, collector: OutboxRelayFailedTotal},
	{name: "outbox_relay_lag_seconds", help: "Latency from outbox event creation to successful publish in seconds.", labels: []string{"subject"}, collector: OutboxRelayLag},
	{name: "presence_aggregate_duration_seconds", help: "Duration of one presence aggregation run in seconds.", labels: []string{}, collector: PresenceAggregateDuration},
	{name: "presence_aggregate_failures_total", help: "Total presence aggregate or snapshot read/write failures.", labels: []string{}, collector: PresenceAggregateFailures},
	{name: "presence_heartbeat_duration_seconds", help: "Presence heartbeat latency in seconds.", labels: []string{}, collector: PresenceHeartbeatDuration},
	{name: "presence_heartbeats_total", help: "Total presence heartbeats by result (ok|degraded).", labels: []string{"result"}, collector: PresenceHeartbeatsTotal},
	{name: "presence_online_current", help: "Current online players from the latest presence snapshot.", labels: []string{"region"}, collector: PresenceOnlineCurrent},
	{name: "presence_online_peak", help: "Peak online players from the latest presence snapshot.", labels: []string{"region"}, collector: PresenceOnlinePeak},
	{name: "presence_snapshot_stale", help: "Whether the presence snapshot is stale or missing (1=stale, 0=fresh).", labels: []string{"region"}, collector: PresenceSnapshotStale},
	{name: "player_quest_claim_total", help: "Total player quest reward claims by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: QuestClaimTotal},
	{name: "rank_settlement_total", help: "Total rank season settlement runs by result (ok|failed).", labels: []string{"result"}, collector: RankSettlementTotal},
	{name: "rank_updates_total", help: "Total rank score updates by result (ok|skipped|rejected|failed).", labels: []string{"result"}, collector: RankUpdatesTotal},
	{name: "ratelimit_rejected_total", help: "Total requests rejected by rate limiter.", labels: []string{"dimension"}, collector: RateLimitRejectedTotal},
	{name: "reconcile_duration_seconds", help: "Duration of one reconcile run in seconds.", labels: []string{}, collector: ReconcileDuration},
	{name: "reconcile_mismatches", help: "Number of data consistency mismatches found by the latest reconcile run.", labels: []string{"check"}, collector: ReconcileMismatches},
	{name: "player_retention_event_total", help: "Total retention progress events consumed by subject and result (ok|duplicate|failed).", labels: []string{"subject", "result"}, collector: RetentionEventTotal},
	{name: "risk_events_total", help: "Total risk events by type.", labels: []string{"type"}, collector: RiskEventsTotal},
	{name: "gateway_session_check_total", help: "Total gateway session checks by result (ok|mismatch|banned|fail_open).", labels: []string{"result"}, collector: SessionCheckTotal},
	{name: "shop_compensate_total", help: "Total shop order compensation actions (retry_deliver|close_created|failed).", labels: []string{"action"}, collector: ShopCompensateTotal},
	{name: "shop_purchase_total", help: "Total shop purchases by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: ShopPurchaseTotal},
	{name: "player_signin_total", help: "Total player sign-in attempts by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: SigninTotal},
	{name: "social_assist_resolve_total", help: "Total assist resolution requests by result.", labels: []string{"result"}, collector: SocialAssistResolveTotal},
	{name: "social_boss_damage_total", help: "Total boss damage event processing by result.", labels: []string{"result"}, collector: SocialBossDamageTotal},
	{name: "social_boss_reward_total", help: "Total boss reward grants by result.", labels: []string{"result"}, collector: SocialBossRewardTotal},
	{name: "social_boss_settle_total", help: "Total boss settlement runs by result (ok|duplicate|failed).", labels: []string{"result"}, collector: SocialBossSettleTotal},
	{name: "social_chat_messages_total", help: "Total social chat operations by channel and result.", labels: []string{"channel", "result"}, collector: SocialChatMessagesTotal},
	{name: "social_chat_rejected_total", help: "Total rejected social chat messages by reason.", labels: []string{"reason"}, collector: SocialChatRejectedTotal},
	{name: "social_dependency_degraded_total", help: "Total social dependency failures handled by degradation.", labels: []string{"dependency"}, collector: SocialDependencyDegradedTotal},
	{name: "social_friend_gifts_total", help: "Total social stamina gift operations by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: SocialFriendGiftsTotal},
	{name: "social_friend_requests_total", help: "Total social friend request operations by action and result.", labels: []string{"action", "result"}, collector: SocialFriendRequestsTotal},
	{name: "social_guild_actions_total", help: "Total social guild actions by action and result.", labels: []string{"action", "result"}, collector: SocialGuildActionsTotal},
	{name: "stage_reward_claim_total", help: "Total stage reward claims by result (ok|duplicate|rejected|failed).", labels: []string{"result"}, collector: StageRewardClaimTotal},
}

// TestMetricContractStable 验证所有导出指标的名称、Help 与标签与契约清单完全一致。
//
// 通过 Collector.Describe 获取描述符，不依赖是否有样本上报；任何改名/增删标签都会失败。
func TestMetricContractStable(t *testing.T) {
	for _, item := range metricContract {
		item := item
		t.Run(item.name, func(t *testing.T) {
			ch := make(chan *prometheus.Desc, 4)
			item.collector.Describe(ch)
			close(ch)
			var desc *prometheus.Desc
			for d := range ch {
				if desc == nil {
					desc = d
				}
			}
			if desc == nil {
				t.Fatalf("collector %s has no descriptor", item.name)
			}
			got := desc.String()
			wantLabels := "{" + strings.Join(item.labels, ",") + "}"
			fragments := []string{
				fmt.Sprintf("fqName: %q", item.name),
				fmt.Sprintf("help: %q", item.help),
				"constLabels: {}",
				"variableLabels: " + wantLabels,
			}
			for _, fragment := range fragments {
				if !strings.Contains(got, fragment) {
					t.Fatalf("desc mismatch for %s: want %q in %s", item.name, fragment, got)
				}
			}
		})
	}
}

// forbiddenMetricLabels 列出绝不允许作为指标标签的高基数/敏感字段名。
//
// 标签值必须来自代码内的固定枚举（result/action/driver 等）；
// HTTP path 仅允许路由模板（c.FullPath()，未匹配记 unmatched），不可传原始请求路径。
var forbiddenMetricLabels = map[string]bool{
	"player_id":    true,
	"battle_id":    true,
	"challenge_id": true,
	"user_id":      true,
	"account_id":   true,
	"order_id":     true,
	"device_id":    true,
	"trace_id":     true,
	"request_id":   true,
	"raw_path":     true,
	"full_path":    true,
	"url":          true,
}

// allowedMetricLabels 是契约清单中已登记的标签名白名单，新增标签必须先在契约中评审。
var allowedMetricLabels = map[string]bool{
	"action": true, "channel": true, "check": true, "code": true, "dependency": true,
	"dimension": true, "driver": true, "method": true, "mode": true, "path": true,
	"platform": true, "reason": true, "region": true, "result": true, "service": true,
	"subject": true, "table": true, "target": true, "type": true, "worker": true,
}

// TestMetricLabelCardinalityPolicy 验证所有指标标签都通过基数约束：禁止高基数字段且在白名单内。
func TestMetricLabelCardinalityPolicy(t *testing.T) {
	for _, item := range metricContract {
		for _, label := range item.labels {
			if forbiddenMetricLabels[label] {
				t.Fatalf("metric %s uses forbidden high-cardinality label %q", item.name, label)
			}
			if !allowedMetricLabels[label] {
				t.Fatalf("metric %s uses unregistered label %q; update contract and cardinality policy after review", item.name, label)
			}
		}
	}
}
