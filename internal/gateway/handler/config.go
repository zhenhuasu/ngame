package handler

import (
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	configv1 "ngame/api/gen/go/config/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
	"ngame/pkg/reward"
)

// GetStage 获取关卡配置。
func (h *Handlers) GetStage(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		httpx.Fail(c, errcode.InvalidArgument, "invalid stage id")
		return
	}
	resp, err := h.Config.GetStage(c.Request.Context(), &configv1.GetStageRequest{StageId: int32(id)})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, resp)
}

// ListStages 返回章节与关卡目录，并聚合当前玩家进度给出每关解锁与可领奖状态。
//
// 解锁规则与 player.CheckStageUnlock 保持一致（前置关卡星级达标才解锁），
// 可领奖类型按 stage_meta 奖励配置档位计算，玩家最终领奖仍以 player 服务校验为准。
func (h *Handlers) ListStages(c *gin.Context) {
	ctx := c.Request.Context()
	resp, err := h.Config.ListStages(ctx, &configv1.ListStagesRequest{})
	if err != nil {
		fail(c, err)
		return
	}
	progress, err := h.Player.GetProgress(ctx, &playerv1.GetProgressRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	starsByStage := make(map[int32]int32, len(progress.GetProgresses()))
	bestTicksByStage := make(map[int32]int32, len(progress.GetProgresses()))
	for _, p := range progress.GetProgresses() {
		starsByStage[p.GetStageId()] = p.GetStars()
		bestTicksByStage[p.GetStageId()] = p.GetBestTicks()
	}
	claimedByStage := make(map[int32]map[string]bool, len(progress.GetClaims()))
	for _, cl := range progress.GetClaims() {
		if claimedByStage[cl.GetStageId()] == nil {
			claimedByStage[cl.GetStageId()] = make(map[string]bool)
		}
		claimedByStage[cl.GetStageId()][cl.GetClaimType()] = true
	}

	stages := make([]gin.H, 0, len(resp.GetStages()))
	for _, st := range resp.GetStages() {
		stars := starsByStage[st.GetStageId()]
		claimable := claimableStageRewards(st, stars, claimedByStage[st.GetStageId()])
		stages = append(stages, gin.H{
			"stage_id":                st.GetStageId(),
			"name":                    st.GetName(),
			"chapter_id":              st.GetChapterId(),
			"chapter_name":            st.GetChapterName(),
			"chapter_order":           st.GetChapterOrder(),
			"stage_order":             st.GetStageOrder(),
			"unlock_prev_stage_id":    st.GetUnlockPrevStageId(),
			"unlock_prev_stars":       st.GetUnlockPrevStars(),
			"first_clear_reward_json": st.GetFirstClearRewardJson(),
			"star_rewards_json":       st.GetStarRewardsJson(),
			"enabled":                 st.GetEnabled(),
			"unlocked":                stageUnlocked(st, starsByStage),
			"stars":                   stars,
			"best_ticks":              bestTicksByStage[st.GetStageId()],
			"reward_claimable":        len(claimable) > 0,
			"claimable_rewards":       claimable,
		})
	}
	httpx.OK(c, gin.H{"stages": stages})
}

// stageUnlocked 按目录元数据判断关卡是否已解锁；禁用关卡始终不可玩。
func stageUnlocked(st *configv1.StageInfo, starsByStage map[int32]int32) bool {
	if !st.GetEnabled() {
		return false
	}
	if st.GetUnlockPrevStageId() == 0 {
		return true
	}
	required := st.GetUnlockPrevStars()
	if required <= 0 {
		required = 1
	}
	return starsByStage[st.GetUnlockPrevStageId()] >= required
}

// claimableStageRewards 计算当前可领取的奖励类型，返回按首通、星级升序排列的 claim_type 列表。
//
// 配置解析失败时返回已确定的首通可领状态，不因单条错误配置阻断整个目录展示。
func claimableStageRewards(st *configv1.StageInfo, stars int32, claimed map[string]bool) []string {
	out := make([]string, 0, 2)
	if !st.GetEnabled() {
		return out
	}
	if stars >= 1 && !claimed["first_clear"] {
		out = append(out, "first_clear")
	}
	rewards, err := reward.ParseMap(st.GetStarRewardsJson())
	if err != nil {
		return out
	}
	type starTier struct {
		required  int
		claimType string
	}
	tiers := make([]starTier, 0, len(rewards))
	for key := range rewards {
		claimType := key
		rawLevel := key
		if strings.HasPrefix(key, "stars_") {
			rawLevel = strings.TrimPrefix(key, "stars_")
		} else {
			// 兼容 {"3": {...}} 写法，统一归一化为 player 服务接受的 stars_N
			claimType = "stars_" + key
		}
		required, err := strconv.Atoi(rawLevel)
		// 只展示 player.ClaimStageReward 会接受的档位，避免出现点不动的领奖入口
		if err != nil || required <= 0 || required > 3 {
			continue
		}
		if int(stars) >= required && !claimed[claimType] {
			tiers = append(tiers, starTier{required: required, claimType: claimType})
		}
	}
	sort.Slice(tiers, func(i, j int) bool {
		if tiers[i].required != tiers[j].required {
			return tiers[i].required < tiers[j].required
		}
		return tiers[i].claimType < tiers[j].claimType
	})
	for _, tier := range tiers {
		out = append(out, tier.claimType)
	}
	return out
}
