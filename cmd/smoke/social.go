package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ngame/engine"
)

// playerProfileSnapshot 是社交冒烟中需要断言的最小资料快照。
type playerProfileSnapshot struct {
	PlayerID int64 `json:"player_id"`
	Gold     int64 `json:"gold"`
	Stamina  int64 `json:"stamina"`
}

// readPlayerProfile 读取当前令牌对应玩家的资料快照。
func readPlayerProfile(c *client) (playerProfileSnapshot, error) {
	var p playerProfileSnapshot
	resp, err := c.do(http.MethodGet, "/api/v1/player/profile", nil, &p)
	if err != nil {
		return p, err
	}
	if resp.Code != 0 {
		return p, fmt.Errorf("get profile: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return p, nil
}

// adminConfigCurrent 查询配置当前版本；不存在时返回 found=false 与 version=0。
//
// 管理端 GET 配置对未发布项返回非 0 业务码，这里将其归一为“未配置”，
// 便于冒烟按期望版本发起首次发布或后续更新。
func adminConfigCurrent(admin *client, configType, configKey string) (version int32, raw string, found bool, err error) {
	var entry struct {
		Version    int32  `json:"version"`
		ConfigJSON string `json:"config_json"`
	}
	resp, err := admin.do(http.MethodGet, "/api/v1/admin/configs/"+configType+"/"+configKey, nil, &entry)
	if err != nil {
		return 0, "", false, err
	}
	if resp.Code != 0 {
		return 0, "", false, nil
	}
	return entry.Version, entry.ConfigJSON, true, nil
}

// publishConfigWithApproval 走完整双人审批流程发布配置，并返回生效后的版本号。
//
// 申请使用静态 break-glass token（operator_id=0），审批使用独立会话管理员，
// 保证申请人与审批人不同；首次发布返回 approval_required 时自动批准后重新提交。
func publishConfigWithApproval(staticClient, reviewer *client, configType, configKey, configJSON string, expectedVersion int32) (int32, error) {
	var result struct {
		OK               bool   `json:"ok"`
		ApprovalRequired bool   `json:"approval_required"`
		ApprovalID       string `json:"approval_id"`
		Entry            *struct {
			Version int32 `json:"version"`
		} `json:"entry"`
	}
	body := map[string]any{
		"config_json":      configJSON,
		"expected_version": expectedVersion,
		"reason":           "smoke social verification",
	}
	resp, err := staticClient.do(http.MethodPost,
		"/api/v1/admin/configs/"+configType+"/"+configKey+"/publish", body, &result)
	if err != nil {
		return 0, err
	}
	if resp.Code != 0 {
		return 0, fmt.Errorf("publish %s/%s: code=%d msg=%s", configType, configKey, resp.Code, resp.Msg)
	}
	if result.ApprovalRequired {
		if result.ApprovalID == "" {
			return 0, fmt.Errorf("publish %s/%s approval_required without approval_id", configType, configKey)
		}
		var approval struct {
			ApprovalID string `json:"approval_id"`
			Status     string `json:"status"`
		}
		resp, err = reviewer.do(http.MethodPost,
			"/api/v1/admin/approvals/"+result.ApprovalID+"/approve",
			map[string]any{"comment": "smoke approve"}, &approval)
		if err != nil {
			return 0, err
		}
		if resp.Code != 0 || approval.Status != "approved" {
			return 0, fmt.Errorf("approve %s: code=%d msg=%s status=%s",
				result.ApprovalID, resp.Code, resp.Msg, approval.Status)
		}
		result = struct {
			OK               bool   `json:"ok"`
			ApprovalRequired bool   `json:"approval_required"`
			ApprovalID       string `json:"approval_id"`
			Entry            *struct {
				Version int32 `json:"version"`
			} `json:"entry"`
		}{}
		// 携带审批单号重新提交；服务端以审批单冻结内容覆盖请求内容并保证只能执行一次。
		body["approval_id"] = approval.ApprovalID
		resp, err = staticClient.do(http.MethodPost,
			"/api/v1/admin/configs/"+configType+"/"+configKey+"/publish", body, &result)
		if err != nil {
			return 0, err
		}
		if resp.Code != 0 || !result.OK || result.Entry == nil {
			return 0, fmt.Errorf("execute approved publish %s/%s: code=%d msg=%s ok=%v",
				configType, configKey, resp.Code, resp.Msg, result.OK)
		}
	}
	if result.Entry == nil {
		return 0, fmt.Errorf("publish %s/%s missing entry", configType, configKey)
	}
	return result.Entry.Version, nil
}

// createSmokeSessionAdmin 创建一个具备管理员权限的会话管理员并登录。
// 该账号既作为配置审批人（不能与静态 token 申请人相同），也用于验证社交治理的 operator_id 审计。
func createSmokeSessionAdmin(staticClient *client) (reviewer *client, username string, err error) {
	suffix := time.Now().UnixNano()
	username = fmt.Sprintf("smoke_social_%d", suffix)
	password := "SmokePass#123456"
	var profile struct {
		ID       int64    `json:"id"`
		Username string   `json:"username"`
		Roles    []string `json:"roles"`
	}
	resp, err := staticClient.do(http.MethodPost, "/api/v1/admin/admins", map[string]any{
		"username": username, "password": password,
		"display_name": "smoke social admin", "roles": []string{"admin"},
	}, &profile)
	if err != nil {
		return nil, "", err
	}
	if resp.Code != 0 || profile.ID <= 0 {
		return nil, "", fmt.Errorf("create smoke admin: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var login struct {
		Token string `json:"token"`
	}
	loginClient := &client{base: staticClient.base, hc: staticClient.hc}
	resp, err = loginClient.do(http.MethodPost, "/api/v1/admin/login", map[string]any{
		"username": username, "password": password,
	}, &login)
	if err != nil {
		return nil, "", err
	}
	if resp.Code != 0 || login.Token == "" {
		return nil, "", fmt.Errorf("smoke admin login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	reviewer = &client{base: staticClient.base, hc: staticClient.hc, token: login.Token}
	return reviewer, username, nil
}

// ensureSocialFeatureFlags 发布并等待社交相关功能开关对当前玩家生效。
//
// 功能开关默认关闭；首次运行会验证双人审批发布链路，已开启且覆盖全量时跳过重复发布。
func ensureSocialFeatureFlags(staticClient, reviewer *client, player *client) error {
	flags := []string{"social.friend", "social.guild", "social.chat", "social.assist", "social.boss"}
	suffix := time.Now().UnixNano()
	for _, name := range flags {
		version, raw, found, err := adminConfigCurrent(staticClient, "feature_flag", name)
		if err != nil {
			return err
		}
		if found {
			var cur struct {
				Enabled    bool     `json:"enabled"`
				Regions    []string `json:"regions"`
				Percentage int32    `json:"percentage"`
			}
			if json.Unmarshal([]byte(raw), &cur) == nil && cur.Enabled &&
				cur.Percentage >= 100 && len(cur.Regions) == 0 {
				continue
			}
		}
		// description 携带运行时间戳，避免重复修复同一开关时复用已执行的审批单。
		payload, _ := json.Marshal(map[string]any{
			"enabled": true, "percentage": 100,
			"description": fmt.Sprintf("smoke social flag %d", suffix),
		})
		if _, err := publishConfigWithApproval(staticClient, reviewer, "feature_flag", name,
			string(payload), version); err != nil {
			return err
		}
	}

	// 助战配置：仅允许关卡 1/4 与塔 1/2，等级上限 100，每日次数每次运行保持足够大且几乎唯一，
	// 避免重复发布命中同一审批单。
	assistPayload, _ := json.Marshal(map[string]any{
		"enabled":           true,
		"allowed_stage_ids": []int32{1, 4},
		"allowed_tower_ids": []int32{1, 2},
		"max_tower_level":   100,
		"daily_limit":       int32(3 + (suffix % 900)),
	})
	assistVersion, assistRaw, assistFound, err := adminConfigCurrent(staticClient, "assist_config", "default")
	if err != nil {
		return err
	}
	assistSatisfied := false
	if assistFound {
		var cur struct {
			Enabled       bool    `json:"enabled"`
			AllowedStages []int32 `json:"allowed_stage_ids"`
			MaxTowerLevel int32   `json:"max_tower_level"`
			DailyLimit    int32   `json:"daily_limit"`
		}
		if json.Unmarshal([]byte(assistRaw), &cur) == nil && cur.Enabled &&
			cur.MaxTowerLevel >= 1 && cur.DailyLimit >= 1 && len(cur.AllowedStages) > 0 {
			assistSatisfied = true
		}
	}
	if !assistSatisfied {
		if _, err := publishConfigWithApproval(staticClient, reviewer, "assist_config", "default",
			string(assistPayload), assistVersion); err != nil {
			return err
		}
	}

	// 网关功能开关有秒级本地/Redis 缓存，轮询接口直到全部生效。
	return waitUntil(20*time.Second, func() (bool, error) {
		var reply struct {
			Flags []struct {
				Name string `json:"name"`
			} `json:"flags"`
		}
		resp, err := player.do(http.MethodGet, "/api/v1/feature-flags", nil, &reply)
		if err != nil {
			return false, err
		}
		if resp.Code != 0 {
			return false, fmt.Errorf("list feature flags: code=%d msg=%s", resp.Code, resp.Msg)
		}
		seen := make(map[string]bool, len(reply.Flags))
		for _, f := range reply.Flags {
			seen[f.Name] = true
		}
		for _, name := range flags {
			if !seen[name] {
				return false, nil
			}
		}
		return true, nil
	})
}

// runSocialSmoke 验证阶段三批次 D 的社交全链路：
// 配置审批发布 → 好友申请/体力赠礼 → 公会创建/申请/捐献/审批/解散 →
// 聊天短轮询/敏感词/举报治理/系统消息 → 助战开局 → 管理端 Boss 创建、伤害累计、排行、自动结算与审计。
func runSocialSmoke(c *client, mainPlayerID int64, other *client, otherPlayerID int64) error {
	staticAdmin := &client{base: c.base, hc: c.hc, admin: c.admin}
	reviewer, reviewerName, err := createSmokeSessionAdmin(staticAdmin)
	if err != nil {
		return fmt.Errorf("setup smoke admin: %w", err)
	}
	if err := ensureSocialFeatureFlags(staticAdmin, reviewer, c); err != nil {
		return fmt.Errorf("setup social configs: %w", err)
	}
	fmt.Printf("43. social feature flags & assist config approved and visible\n")

	// ===== 好友申请、接受、体力赠礼与领取 =====
	otherBefore, err := readPlayerProfile(other)
	if err != nil {
		return err
	}
	var friendReq struct {
		ID         int64  `json:"id"`
		FromID     int64  `json:"from_player_id"`
		ToID       int64  `json:"to_player_id"`
		Status     string `json:"status"`
		RequestMsg string `json:"message"`
	}
	resp, err := c.do(http.MethodPost, "/api/v1/friends/requests", map[string]any{
		"target_player_id": otherPlayerID, "message": "smoke friend request",
	}, &friendReq)
	if err != nil {
		return err
	}
	if resp.Code != 0 || friendReq.ID <= 0 || friendReq.Status != "pending" {
		return fmt.Errorf("send friend request: code=%d msg=%s data=%+v", resp.Code, resp.Msg, friendReq)
	}
	var inbox struct {
		Requests []struct {
			ID     int64  `json:"id"`
			FromID int64  `json:"from_player_id"`
			Status string `json:"status"`
		} `json:"requests"`
	}
	resp, err = other.do(http.MethodGet, "/api/v1/friends/requests?direction=inbox", nil, &inbox)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list friend requests: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundReq := false
	for _, r := range inbox.Requests {
		if r.ID == friendReq.ID && r.FromID == mainPlayerID {
			foundReq = true
			break
		}
	}
	if !foundReq {
		return fmt.Errorf("friend request %d not found in inbox: %+v", friendReq.ID, inbox.Requests)
	}
	var responded struct {
		Status string `json:"status"`
	}
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/friends/requests/%d/respond", friendReq.ID),
		map[string]any{"accept": true}, &responded)
	if err != nil {
		return err
	}
	if resp.Code != 0 || responded.Status != "approved" {
		return fmt.Errorf("respond friend request: code=%d msg=%s status=%s", resp.Code, resp.Msg, responded.Status)
	}
	// 重复同意幂等。
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/friends/requests/%d/respond", friendReq.ID),
		map[string]any{"accept": true}, &responded)
	if err != nil {
		return err
	}
	if resp.Code != 0 || responded.Status != "approved" {
		return fmt.Errorf("duplicate accept friend request: code=%d msg=%s status=%s", resp.Code, resp.Msg, responded.Status)
	}
	var friends struct {
		Friends []struct {
			PlayerID int64 `json:"player_id"`
		} `json:"friends"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/friends", nil, &friends)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list friends: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundFriend := false
	for _, f := range friends.Friends {
		if f.PlayerID == otherPlayerID {
			foundFriend = true
			break
		}
	}
	if !foundFriend {
		return fmt.Errorf("friend %d not found in main player friend list", otherPlayerID)
	}

	var gift struct {
		ID     int64  `json:"id"`
		Amount int64  `json:"amount"`
		Status string `json:"status"`
		BizID  string `json:"biz_id"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/friends/gifts", map[string]any{"friend_id": otherPlayerID}, &gift)
	if err != nil {
		return err
	}
	if resp.Code != 0 || gift.ID <= 0 || gift.Status != "pending" || gift.Amount <= 0 {
		return fmt.Errorf("send stamina gift: code=%d msg=%s data=%+v", resp.Code, resp.Msg, gift)
	}
	// 同一对好友每日重复赠送返回同一记录，不重复创建。
	var giftDup struct {
		ID    int64  `json:"id"`
		BizID string `json:"biz_id"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/friends/gifts", map[string]any{"friend_id": otherPlayerID}, &giftDup)
	if err != nil {
		return err
	}
	if resp.Code != 0 || giftDup.ID != gift.ID || giftDup.BizID != gift.BizID {
		return fmt.Errorf("duplicate stamina gift not idempotent: first=%+v dup=%+v", gift, giftDup)
	}
	var received struct {
		Gifts []struct {
			ID    int64  `json:"id"`
			BizID string `json:"biz_id"`
		} `json:"gifts"`
	}
	resp, err = other.do(http.MethodGet, "/api/v1/friends/gifts?received=true", nil, &received)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list received gifts: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundGift := false
	for _, g := range received.Gifts {
		if g.BizID == gift.BizID {
			foundGift = true
			break
		}
	}
	if !foundGift {
		return fmt.Errorf("gift %s not found in receiver list", gift.BizID)
	}
	var claim struct {
		Claimed        int32 `json:"claimed"`
		Amount         int64 `json:"amount"`
		StaminaBalance int64 `json:"stamina_balance"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/friends/gifts/claim", map[string]any{}, &claim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || claim.Claimed < 1 || claim.Amount < gift.Amount {
		return fmt.Errorf("claim stamina gifts: code=%d msg=%s data=%+v", resp.Code, resp.Msg, claim)
	}
	otherAfter, err := readPlayerProfile(other)
	if err != nil {
		return err
	}
	if otherAfter.Stamina != otherBefore.Stamina+gift.Amount || claim.StaminaBalance != otherAfter.Stamina {
		return fmt.Errorf("stamina balance mismatch: before=%d after=%d claim_balance=%d gift=%d",
			otherBefore.Stamina, otherAfter.Stamina, claim.StaminaBalance, gift.Amount)
	}
	// 重复领取不重复入账。
	var claimDup struct {
		Claimed        int32 `json:"claimed"`
		StaminaBalance int64 `json:"stamina_balance"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/friends/gifts/claim", map[string]any{}, &claimDup)
	if err != nil {
		return err
	}
	if resp.Code != 0 || claimDup.Claimed != 0 || claimDup.StaminaBalance != otherAfter.Stamina {
		return fmt.Errorf("duplicate gift claim not idempotent: %+v", claimDup)
	}
	fmt.Printf("44. social friend & stamina gift ok: stamina %d -> %d\n", otherBefore.Stamina, otherAfter.Stamina)

	// ===== 公会：open 直接加入、官职、捐献幂等、approval 审批与解散 =====
	ts := time.Now().UnixNano()
	openName := fmt.Sprintf("smoke-open-%d", ts)
	var guild struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		MemberCount int32  `json:"member_count"`
		JoinType    string `json:"join_type"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/guilds", map[string]any{
		"name": openName, "notice": "smoke open guild", "join_type": "open",
	}, &guild)
	if err != nil {
		return err
	}
	if resp.Code != 0 || guild.ID <= 0 || guild.MemberCount != 1 || guild.JoinType != "open" {
		return fmt.Errorf("create open guild: code=%d msg=%s data=%+v", resp.Code, resp.Msg, guild)
	}
	openGuildID := guild.ID
	var app struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/guilds/%d/apply", openGuildID),
		map[string]any{"message": "smoke join open"}, &app)
	if err != nil {
		return err
	}
	if resp.Code != 0 || app.Status != "approved" {
		return fmt.Errorf("apply open guild: code=%d msg=%s data=%+v", resp.Code, resp.Msg, app)
	}
	var guildDetail struct {
		Guild struct {
			ID          int64 `json:"id"`
			MemberCount int32 `json:"member_count"`
			Exp         int64 `json:"exp"`
			Level       int32 `json:"level"`
		} `json:"guild"`
		MyRole         string `json:"my_role"`
		MyContribution int64  `json:"my_contribution"`
		Members        []struct {
			PlayerID     int64  `json:"player_id"`
			Role         string `json:"role"`
			Contribution int64  `json:"contribution"`
		} `json:"members"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/guilds/my", nil, &guildDetail)
	if err != nil {
		return err
	}
	if resp.Code != 0 || guildDetail.Guild.ID != openGuildID || guildDetail.MyRole != "leader" ||
		guildDetail.Guild.MemberCount != 2 || len(guildDetail.Members) != 2 {
		return fmt.Errorf("get my guild after openjoin: code=%d msg=%s data=%+v", resp.Code, resp.Msg, guildDetail)
	}
	var memberRole struct {
		PlayerID int64  `json:"player_id"`
		Role     string `json:"role"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/guilds/members/role", map[string]any{
		"target_player_id": otherPlayerID, "role": "officer",
	}, &memberRole)
	if err != nil {
		return err
	}
	if resp.Code != 0 || memberRole.Role != "officer" {
		return fmt.Errorf("set guild member role: code=%d msg=%s data=%+v", resp.Code, resp.Msg, memberRole)
	}

	// 给 other 账号通过 GM 发奖补足捐献金币，验证钱包幂等扣款。
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/rewards", otherPlayerID), map[string]any{
		"biz_id": fmt.Sprintf("smoke-social-donate-%d", ts), "gold": 2000,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("grant donate gold: code=%d msg=%s", resp.Code, resp.Msg)
	}
	otherGoldBefore, err := readPlayerProfile(other)
	if err != nil {
		return err
	}
	var donate struct {
		Duplicate    bool  `json:"duplicate"`
		Gold         int64 `json:"gold"`
		ExpGain      int64 `json:"exp_gain"`
		Contribution int64 `json:"contribution"`
		GuildLevel   int32 `json:"guild_level"`
		GuildExp     int64 `json:"guild_exp"`
		GoldBalance  int64 `json:"gold_balance"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/guilds/donate", map[string]any{}, &donate)
	if err != nil {
		return err
	}
	if resp.Code != 0 || donate.Duplicate || donate.Gold <= 0 || donate.Contribution <= 0 || donate.GuildExp <= 0 {
		return fmt.Errorf("guild donate: code=%d msg=%s data=%+v", resp.Code, resp.Msg, donate)
	}
	otherGoldAfter, err := readPlayerProfile(other)
	if err != nil {
		return err
	}
	if otherGoldAfter.Gold != otherGoldBefore.Gold-donate.Gold || donate.GoldBalance != otherGoldAfter.Gold {
		return fmt.Errorf("guild donate gold mismatch: before=%d after=%d balance=%d cost=%d",
			otherGoldBefore.Gold, otherGoldAfter.Gold, donate.GoldBalance, donate.Gold)
	}
	var donateDup struct {
		Duplicate bool  `json:"duplicate"`
		GuildExp  int64 `json:"guild_exp"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/guilds/donate", map[string]any{}, &donateDup)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !donateDup.Duplicate || donateDup.GuildExp != donate.GuildExp {
		return fmt.Errorf("duplicate guild donate not idempotent: first=%+v dup=%+v", donate, donateDup)
	}

	// 公会频道消息（发送前验证成员身份）。
	var guildMsg struct {
		ID      int64  `json:"id"`
		Channel string `json:"channel"`
		GuildID int64  `json:"guild_id"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/chat/messages", map[string]any{
		"channel": "guild", "content": "hello guild smoke",
	}, &guildMsg)
	if err != nil {
		return err
	}
	if resp.Code != 0 || guildMsg.ID <= 0 || guildMsg.GuildID != openGuildID {
		return fmt.Errorf("send guild chat: code=%d msg=%s data=%+v", resp.Code, resp.Msg, guildMsg)
	}
	// 退出公会与 approval 公会审批流：other 退出 open，主玩家作为唯一会长退出触发解散，
	// 随后 other 创建 approval 公会并由主玩家申请。
	resp, err = other.do(http.MethodPost, "/api/v1/guilds/leave", map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("leave guild: code=%d msg=%s", resp.Code, resp.Msg)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/guilds/leave", map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("disband open guild via leader leave: code=%d msg=%s", resp.Code, resp.Msg)
	}
	apprName := fmt.Sprintf("smoke-appr-%d", ts)
	var apprGuild struct {
		ID       int64  `json:"id"`
		JoinType string `json:"join_type"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/guilds", map[string]any{
		"name": apprName, "notice": "smoke approval guild", "join_type": "approval",
	}, &apprGuild)
	if err != nil {
		return err
	}
	if resp.Code != 0 || apprGuild.ID <= 0 || apprGuild.JoinType != "approval" {
		return fmt.Errorf("create approval guild: code=%d msg=%s data=%+v", resp.Code, resp.Msg, apprGuild)
	}
	var apprApp struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	resp, err = c.do(http.MethodPost, fmt.Sprintf("/api/v1/guilds/%d/apply", apprGuild.ID),
		map[string]any{"message": "smoke join approval"}, &apprApp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || apprApp.Status != "pending" {
		return fmt.Errorf("apply approval guild: code=%d msg=%s data=%+v", resp.Code, resp.Msg, apprApp)
	}
	var appList struct {
		Applications []struct {
			ID       int64  `json:"id"`
			PlayerID int64  `json:"player_id"`
			Status   string `json:"status"`
		} `json:"applications"`
	}
	resp, err = other.do(http.MethodGet, "/api/v1/guilds/applications", nil, &appList)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list guild applications: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundApp := false
	for _, a := range appList.Applications {
		if a.ID == apprApp.ID && a.PlayerID == mainPlayerID {
			foundApp = true
			break
		}
	}
	if !foundApp {
		return fmt.Errorf("guild application %d not found", apprApp.ID)
	}
	var apprResp struct {
		Status string `json:"status"`
	}
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/guilds/applications/%d/respond", apprApp.ID),
		map[string]any{"accept": true}, &apprResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || apprResp.Status != "approved" {
		return fmt.Errorf("approve guild application: code=%d msg=%s data=%+v", resp.Code, resp.Msg, apprResp)
	}
	// A 退出 approval 公会，other 会长成为最后成员后解散（或直接解散并移除成员）。
	resp, err = c.do(http.MethodPost, "/api/v1/guilds/leave", map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("leave approval guild: code=%d msg=%s", resp.Code, resp.Msg)
	}
	resp, err = other.do(http.MethodPost, "/api/v1/guilds/disband", map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("disband guild: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Printf("45. social guild ok: create/join/role/donate(dup)/channel/approval/disband\n")

	// ===== 聊天短轮询、敏感词、举报与治理、系统消息 =====
	var worldList struct {
		Messages []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/chat/messages?channel=world&limit=20", nil, &worldList)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list world chat: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var sinceID int64
	for _, m := range worldList.Messages {
		if m.ID > sinceID {
			sinceID = m.ID
		}
	}
	var worldMsg struct {
		ID       int64  `json:"id"`
		Channel  string `json:"channel"`
		SenderID int64  `json:"sender_id"`
		Content  string `json:"content"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/chat/messages", map[string]any{
		"channel": "world", "content": "smoke world hello",
	}, &worldMsg)
	if err != nil {
		return err
	}
	if resp.Code != 0 || worldMsg.ID <= sinceID || worldMsg.SenderID != mainPlayerID {
		return fmt.Errorf("send world chat: code=%d msg=%s data=%+v", resp.Code, resp.Msg, worldMsg)
	}
	var delta struct {
		Messages []struct {
			ID      int64  `json:"id"`
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"messages"`
	}
	resp, err = other.do(http.MethodGet, fmt.Sprintf("/api/v1/chat/messages?channel=world&since_id=%d", sinceID), nil, &delta)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("poll world chat: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundMsg := false
	for _, m := range delta.Messages {
		if m.ID == worldMsg.ID {
			foundMsg = true
			break
		}
	}
	if !foundMsg {
		return fmt.Errorf("polled chat missing message %d", worldMsg.ID)
	}
	// 敏感词发送应被拒绝。
	resp, err = c.do(http.MethodPost, "/api/v1/chat/messages", map[string]any{
		"channel": "world", "content": "官方代充联系我",
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("sensitive chat message was accepted")
	}
	var report struct {
		ID        int64  `json:"id"`
		MessageID int64  `json:"message_id"`
		Status    string `json:"status"`
	}
	resp, err = other.do(http.MethodPost, fmt.Sprintf("/api/v1/chat/messages/%d/report", worldMsg.ID),
		map[string]any{"reason": "smoke spam"}, &report)
	if err != nil {
		return err
	}
	if resp.Code != 0 || report.ID <= 0 || report.Status != "open" {
		return fmt.Errorf("report chat message: code=%d msg=%s data=%+v", resp.Code, resp.Msg, report)
	}
	var reports struct {
		Reports []struct {
			ID        int64  `json:"id"`
			MessageID int64  `json:"message_id"`
			Status    string `json:"status"`
		} `json:"reports"`
	}
	resp, err = reviewer.do(http.MethodGet, "/api/v1/admin/social/chat/reports?status=open", nil, &reports)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("admin list chat reports: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundReport := false
	for _, r := range reports.Reports {
		if r.ID == report.ID && r.MessageID == worldMsg.ID {
			foundReport = true
			break
		}
	}
	if !foundReport {
		return fmt.Errorf("chat report %d not found in admin list", report.ID)
	}
	var resolved struct {
		Status string `json:"status"`
	}
	resp, err = reviewer.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/social/chat/reports/%d/resolve", report.ID),
		map[string]any{"action": "delete", "remark": "smoke delete"}, &resolved)
	if err != nil {
		return err
	}
	if resp.Code != 0 || resolved.Status != "deleted" {
		return fmt.Errorf("resolve chat report: code=%d msg=%s data=%+v", resp.Code, resp.Msg, resolved)
	}
	// 被删除消息不应再出现在短轮询结果中。
	resp, err = other.do(http.MethodGet, fmt.Sprintf("/api/v1/chat/messages?channel=world&since_id=%d", sinceID), nil, &delta)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("poll world chat after delete: code=%d msg=%s", resp.Code, resp.Msg)
	}
	for _, m := range delta.Messages {
		if m.ID == worldMsg.ID {
			return fmt.Errorf("deleted chat message %d still visible", worldMsg.ID)
		}
	}
	var sysMsg struct {
		ID      int64  `json:"id"`
		Channel string `json:"channel"`
		Content string `json:"content"`
	}
	resp, err = reviewer.do(http.MethodPost, "/api/v1/admin/social/system-messages", map[string]any{
		"content": "smoke system notice", "reason": "smoke broadcast",
	}, &sysMsg)
	if err != nil {
		return err
	}
	if resp.Code != 0 || sysMsg.ID <= 0 || sysMsg.Channel != "system" {
		return fmt.Errorf("admin send system message: code=%d msg=%s data=%+v", resp.Code, resp.Msg, sysMsg)
	}
	var sysList struct {
		Messages []struct {
			ID   int64 `json:"id"`
			Text string
		} `json:"messages"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/chat/messages?channel=system&limit=20", nil, &sysList)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list system chat: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundSys := false
	for _, m := range sysList.Messages {
		if m.ID == sysMsg.ID {
			foundSys = true
			break
		}
	}
	if !foundSys {
		return fmt.Errorf("system message %d not visible in chat poll", sysMsg.ID)
	}
	// 管理端写操作的审计必须记录真实会话管理员与 operator_id。
	if err := assertSocialAudit(reviewer, "social.chat_report.resolve", reviewerName, `"action":"delete"`); err != nil {
		return err
	}
	fmt.Printf("46. social chat ok: poll/sensitive/report-resolve(delete)/system message/audit\n")

	// ===== 助战开局：other 借用主玩家的塔打关卡 1 =====
	var assistStart struct {
		BattleID      string `json:"battle_id"`
		Seed          uint64 `json:"seed"`
		ConfigVersion int32  `json:"config_version"`
		ConfigJSON    string `json:"config_json"`
		EngineVersion int32  `json:"engine_version"`
	}
	resp, err = other.do(http.MethodPost, "/api/v1/battle/start", map[string]any{
		"stage_id": 1, "assist_player_id": mainPlayerID,
	}, &assistStart)
	if err != nil {
		return err
	}
	if resp.Code != 0 || assistStart.BattleID == "" || assistStart.ConfigJSON == "" {
		return fmt.Errorf("assist battle start: code=%d msg=%s data=%+v", resp.Code, resp.Msg, assistStart)
	}
	fmt.Printf("47. social assist battle start ok: battle=%s\n", assistStart.BattleID)

	// ===== Boss：管理端创建、挑战、伤害累计与排行、自动结算、幂等与审计 =====
	now := time.Now().Unix()
	goldBeforeBoss, err := readPlayerProfile(c)
	if err != nil {
		return err
	}
	var boss struct {
		BossID string `json:"boss_id"`
		Status string `json:"status"`
		HP     int64  `json:"hp"`
		MaxHP  int64  `json:"max_hp"`
	}
	resp, err = reviewer.do(http.MethodPost, "/api/v1/admin/social/bosses", map[string]any{
		"scope": "world", "name": fmt.Sprintf("smoke-boss-%d", ts),
		"level": 1, "max_hp": 1000000, "stage_id": 4,
		"damage_base": 10, "damage_per_star": 5, "damage_per_kill": 1, "win_bonus": 20,
		"max_challenges_per_day": 5,
		"start_at":               now - 5, "end_at": now + 10,
		// 用体力作为 Boss 奖励币种：战斗结算本身不会产出体力，可精确断言奖励到账。
		"participation_reward_json": `{"stamina":7}`,
		"rank_rewards_json":         `{"1":{"stamina":11}}`,
		"last_hit_reward_json":      `{"stamina":20}`,
		"reason":                    "smoke boss",
	}, &boss)
	if err != nil {
		return err
	}
	if resp.Code != 0 || boss.BossID == "" || boss.Status != "active" || boss.HP != boss.MaxHP {
		return fmt.Errorf("admin create boss: code=%d msg=%s data=%+v", resp.Code, resp.Msg, boss)
	}
	var visibleBosses struct {
		Bosses []struct {
			BossID string `json:"boss_id"`
		} `json:"bosses"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/bosses?limit=50", nil, &visibleBosses)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list visible bosses: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundBoss := false
	for _, b := range visibleBosses.Bosses {
		if b.BossID == boss.BossID {
			foundBoss = true
			break
		}
	}
	if !foundBoss {
		return fmt.Errorf("created boss %s not visible to player", boss.BossID)
	}
	var challenge struct {
		BattleID      string `json:"battle_id"`
		Seed          uint64 `json:"seed"`
		ConfigVersion int32  `json:"config_version"`
		ConfigJSON    string `json:"config_json"`
		EngineVersion int32  `json:"engine_version"`
		BossID        string `json:"boss_id"`
		ChallengeID   string `json:"challenge_id"`
	}
	resp, err = c.do(http.MethodPost, fmt.Sprintf("/api/v1/bosses/%s/challenge", boss.BossID), map[string]any{}, &challenge)
	if err != nil {
		return err
	}
	if resp.Code != 0 || challenge.BattleID == "" || challenge.ConfigJSON == "" || challenge.ChallengeID == "" {
		return fmt.Errorf("start boss challenge: code=%d msg=%s data=%+v", resp.Code, resp.Msg, challenge)
	}
	var bossCfg engine.Config
	if err := json.Unmarshal([]byte(challenge.ConfigJSON), &bossCfg); err != nil {
		return fmt.Errorf("parse boss stage config: %w", err)
	}
	bossActions := phase2Actions()
	bossResult := engine.Run(challenge.Seed, bossCfg, bossActions)
	if !bossResult.Won {
		return fmt.Errorf("boss challenge local simulation did not win: %+v", bossResult)
	}
	time.Sleep(1100 * time.Millisecond)
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id": challenge.BattleID, "actions": bossActions, "claimed_result": bossResult,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("settle boss battle: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var bossDamage int64
	if err := waitUntil(12*time.Second, func() (bool, error) {
		var r struct {
			Entries []struct {
				Rank     int32 `json:"rank"`
				PlayerID int64 `json:"player_id"`
				Damage   int64 `json:"damage"`
			} `json:"entries"`
		}
		resp, err := c.do(http.MethodGet, fmt.Sprintf("/api/v1/bosses/%s/rank", boss.BossID), nil, &r)
		if err != nil {
			return false, err
		}
		if resp.Code != 0 {
			return false, fmt.Errorf("boss rank: code=%d msg=%s", resp.Code, resp.Msg)
		}
		for _, e := range r.Entries {
			if e.PlayerID == mainPlayerID && e.Damage > 0 {
				bossDamage = e.Damage
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait boss damage: %w", err)
	}
	var bossAfterDamage struct {
		BossID string `json:"boss_id"`
		HP     int64  `json:"hp"`
		Status string `json:"status"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/bosses/"+boss.BossID, nil, &bossAfterDamage)
	if err != nil {
		return err
	}
	if resp.Code != 0 || bossAfterDamage.HP > boss.MaxHP-bossDamage {
		return fmt.Errorf("boss hp did not drop by damage: damage=%d data=%+v", bossDamage, bossAfterDamage)
	}
	// 等待后台定时任务在 end_at 后自动结算；随后管理端手动结算应幂等返回 duplicate。
	if err := waitUntil(25*time.Second, func() (bool, error) {
		var b struct {
			Status  string `json:"status"`
			Settled int64  `json:"settled_at"`
		}
		resp, err := c.do(http.MethodGet, "/api/v1/bosses/"+boss.BossID, nil, &b)
		if err != nil {
			return false, err
		}
		if resp.Code != 0 {
			return false, fmt.Errorf("get boss: code=%d msg=%s", resp.Code, resp.Msg)
		}
		if b.Status == "settled" {
			return true, nil
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait boss auto settle: %w", err)
	}
	var settleReply struct {
		OK          bool   `json:"ok"`
		Duplicate   bool   `json:"duplicate"`
		Status      string `json:"status"`
		TotalDamage int64  `json:"total_damage"`
		RewardCount int32  `json:"reward_count"`
	}
	resp, err = reviewer.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/social/bosses/%s/settle", boss.BossID),
		map[string]any{"reason": "smoke duplicate settle"}, &settleReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !settleReply.OK || !settleReply.Duplicate || settleReply.Status != "settled" {
		return fmt.Errorf("boss settle idempotency: code=%d msg=%s data=%+v", resp.Code, resp.Msg, settleReply)
	}
	// 结算应发放参与奖 7 体力 + 第一名排行奖 11 体力（HP 未归零不触发最后一击奖）。
	if err := waitUntil(8*time.Second, func() (bool, error) {
		p, err := readPlayerProfile(c)
		if err != nil {
			return false, err
		}
		return p.Stamina == goldBeforeBoss.Stamina+18, nil
	}); err != nil {
		p, _ := readPlayerProfile(c)
		return fmt.Errorf("wait boss stamina reward: before=%d after=%d err=%v",
			goldBeforeBoss.Stamina, p.Stamina, err)
	}
	if err := assertSocialAudit(reviewer, "social.boss.create", reviewerName, boss.BossID); err != nil {
		return err
	}
	fmt.Printf("48. social boss ok: damage=%d hp=%d/%d auto-settled duplicate-settle, audit ok\n",
		bossDamage, bossAfterDamage.HP, boss.MaxHP)

	// ===== 黑名单与解除 =====
	resp, err = c.do(http.MethodPost, "/api/v1/friends/block", map[string]any{
		"target_player_id": otherPlayerID, "reason": "smoke block",
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("block player: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var blacklist struct {
		Entries []struct {
			BlockedPlayerID int64 `json:"blocked_player_id"`
		} `json:"entries"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/friends/blacklist", nil, &blacklist)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list blacklist: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundBlocked := false
	for _, e := range blacklist.Entries {
		if e.BlockedPlayerID == otherPlayerID {
			foundBlocked = true
			break
		}
	}
	if !foundBlocked {
		return fmt.Errorf("blocked player %d missing from blacklist", otherPlayerID)
	}
	// 拉黑后好友关系应解除，赠送体力被拒绝。
	resp, err = c.do(http.MethodPost, "/api/v1/friends/gifts", map[string]any{"friend_id": otherPlayerID}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("gift to blocked/non-friend was accepted")
	}
	resp, err = c.do(http.MethodPost, "/api/v1/friends/unblock", map[string]any{
		"target_player_id": otherPlayerID,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("unblock player: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Println("49. social blacklist ok: block/unblock and gift rejection")
	return nil
}

// assertSocialAudit 轮询管理端审计接口，确认指定动作由真实会话管理员落库（operator_id>0）。
func assertSocialAudit(reviewer *client, action, operator, paramsSubstr string) error {
	var lastErr error
	err := waitUntil(6*time.Second, func() (bool, error) {
		var list struct {
			Entries []struct {
				Action     string `json:"action"`
				Operator   string `json:"operator"`
				OperatorID int64  `json:"operator_id"`
				Result     string `json:"result"`
				ParamsJSON string `json:"params_json"`
			} `json:"entries"`
		}
		resp, err := reviewer.do(http.MethodGet,
			"/api/v1/admin/audit-logs?action="+action+"&limit=20", nil, &list)
		if err != nil {
			lastErr = err
			return false, nil
		}
		if resp.Code != 0 {
			lastErr = fmt.Errorf("list audit logs: code=%d msg=%s", resp.Code, resp.Msg)
			return false, nil
		}
		for _, e := range list.Entries {
			if e.Action == action && e.Operator == operator && e.OperatorID > 0 &&
				e.Result == "success" && strings.Contains(e.ParamsJSON, paramsSubstr) {
				return true, nil
			}
		}
		lastErr = fmt.Errorf("audit entry %s operator=%s params contains %q not found", action, operator, paramsSubstr)
		return false, nil
	})
	if err != nil {
		if lastErr != nil {
			return lastErr
		}
		return err
	}
	return nil
}
