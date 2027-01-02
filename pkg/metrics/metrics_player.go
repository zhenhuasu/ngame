package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// StageRewardClaimTotal 统计关卡奖励领取结果：
	// ok=首次发放成功，duplicate=重复领取幂等返回，rejected=条件不满足，failed=下游发放失败。
	StageRewardClaimTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "stage_reward_claim_total",
		Help: "Total stage reward claims by result (ok|duplicate|rejected|failed).",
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
)
