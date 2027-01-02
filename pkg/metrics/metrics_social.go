package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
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

	// SocialDependencyDegradedTotal 统计社交依赖异常时的降级次数。
	SocialDependencyDegradedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "social_dependency_degraded_total",
		Help: "Total social dependency failures handled by degradation.",
	}, []string{"dependency"})
)
