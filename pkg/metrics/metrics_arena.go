package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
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
)
