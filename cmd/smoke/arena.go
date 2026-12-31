package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"ngame/engine"
)

// arenaSeason 是竞技场赛季的网关响应快照。
type arenaSeason struct {
	SeasonID         int64  `json:"season_id"`
	Name             string `json:"name"`
	StartAt          int64  `json:"start_at"`
	EndAt            int64  `json:"end_at"`
	Status           string `json:"status"`
	StageID          int32  `json:"stage_id"`
	DailyChallenges  int32  `json:"daily_challenges"`
	WinPoints        int32  `json:"win_points"`
	LosePoints       int32  `json:"lose_points"`
	DefenseWinPoints int32  `json:"defense_win_points"`
	DefenseDailyCap  int32  `json:"defense_daily_cap"`
	TopN             int32  `json:"top_n"`
	SettledAt        int64  `json:"settled_at"`
}

// arenaDefenseTower 是防守阵容快照中的一座塔。
type arenaDefenseTower struct {
	SlotID  int32 `json:"slot_id"`
	TowerID int32 `json:"tower_id"`
	Level   int32 `json:"level"`
}

// arenaDefense 是版本化防守阵容的网关响应快照。
type arenaDefense struct {
	PlayerID int64               `json:"player_id"`
	SeasonID int64               `json:"season_id"`
	Version  int32               `json:"version"`
	StageID  int32               `json:"stage_id"`
	Towers   []arenaDefenseTower `json:"towers"`
	SkillIDs []int32             `json:"skill_ids"`
}

// arenaChallenge 是单场竞技场挑战的状态与结算摘要。
type arenaChallenge struct {
	ChallengeID         int64  `json:"challenge_id"`
	SeasonID            int64  `json:"season_id"`
	AttackerID          int64  `json:"attacker_id"`
	DefenderID          int64  `json:"defender_id"`
	DefenseVersion      int32  `json:"defense_version"`
	Status              string `json:"status"`
	AttackerWon         bool   `json:"attacker_won"`
	Seed                uint64 `json:"seed"`
	BattleID            string `json:"battle_id"`
	DestroyedTowers     int32  `json:"destroyed_towers"`
	DefenseBaseHP       int64  `json:"defense_base_hp"`
	AttackerRatingDelta int32  `json:"attacker_rating_delta"`
	DefenderRatingDelta int32  `json:"defender_rating_delta"`
	Summary             string `json:"summary"`
}

// arenaRating 是赛季积分与排名快照。
type arenaRating struct {
	PlayerID      int64 `json:"player_id"`
	Rating        int32 `json:"rating"`
	Wins          int32 `json:"wins"`
	Losses        int32 `json:"losses"`
	DefenseWins   int32 `json:"defense_wins"`
	DefenseLosses int32 `json:"defense_losses"`
	Rank          int32 `json:"rank"`
}

// arenaStatus 是玩家竞技场状态响应快照。
type arenaStatus struct {
	Season         arenaSeason  `json:"season"`
	Rating         arenaRating  `json:"rating"`
	ChallengesUsed int32        `json:"challenges_used"`
	ChallengesLeft int32        `json:"challenges_left"`
	Defense        arenaDefense `json:"defense"`
}

// ensureArenaFeatureFlag 确保 arena.pvp 功能开关已开启；已开启则跳过以避免重复审批。
func ensureArenaFeatureFlag(staticClient, reviewer *client) error {
	version, raw, found, err := adminConfigCurrent(staticClient, "feature_flag", "arena.pvp")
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
			return nil
		}
	}
	payload, _ := json.Marshal(map[string]any{
		"enabled": true, "percentage": 100,
		"description": fmt.Sprintf("smoke arena flag %d", time.Now().UnixNano()),
	})
	_, err = publishConfigWithApproval(staticClient, reviewer, "feature_flag", "arena.pvp",
		string(payload), version)
	return err
}

// runArenaSmoke 验证阶段三 5.2 的异步竞技场全链路：
// 功能开关发布 → 双方保存防守阵容（塔等级以库存为准并忽略伪造等级）→ 管理端创建/启停赛季 →
// 对手列表 → 开局本地模拟与结算（强制完整重放）→ 等待异步积分/战报/排行 →
// 篡改结果被拒并收敛挑战状态 → 管理端结算到期赛季与审计落库。
func runArenaSmoke(c *client, mainPlayerID int64, other *client, otherPlayerID int64) error {
	ts := time.Now().UnixNano()
	staticAdmin := &client{base: c.base, hc: c.hc, admin: c.admin}
	reviewer, reviewerName, err := createSmokeSessionAdmin(staticAdmin)
	if err != nil {
		return fmt.Errorf("setup arena admin: %w", err)
	}
	if err := ensureArenaFeatureFlag(staticAdmin, reviewer); err != nil {
		return fmt.Errorf("setup arena feature flag: %w", err)
	}

	// other 玩家解锁防御塔 1（首次解锁免费）；主玩家已在步骤 22 将塔 1 升至 2 级。
	var towerUp struct {
		OK        bool  `json:"ok"`
		Level     int32 `json:"level"`
		Cost      int64 `json:"cost"`
		Duplicate bool  `json:"duplicate"`
	}
	unlockBiz := fmt.Sprintf("smoke-arena-tower-%d", ts)
	resp, err := other.do(http.MethodPost, "/api/v1/towers/1/upgrade",
		map[string]any{"biz_id": unlockBiz}, &towerUp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !towerUp.OK || towerUp.Level < 1 {
		return fmt.Errorf("arena unlock tower for other: code=%d msg=%s data=%+v", resp.Code, resp.Msg, towerUp)
	}

	// 管理端创建进行中的赛季并测试启停下架（使用会话管理员，operator_id>0 触发二次鉴权）。
	now := time.Now().Unix()
	seasonReq := map[string]any{
		"name":              fmt.Sprintf("smoke-arena-%d", ts),
		"start_at":          now - 60,
		"end_at":            now + 3600,
		"stage_id":          1,
		"daily_challenges":  10,
		"reward_rules_json": `[{"rank_from":1,"rank_to":1,"reward":{"gold":100,"diamond":10,"exp":5,"items":[{"item_id":1,"count":2}]}}]`,
		"top_n":             10,
	}
	var season arenaSeason
	resp, err = reviewer.do(http.MethodPost, "/api/v1/admin/arena/seasons", seasonReq, &season)
	if err != nil {
		return err
	}
	if resp.Code != 0 || season.SeasonID <= 0 || season.Status != "active" ||
		season.StageID != 1 || season.DailyChallenges != 10 ||
		season.WinPoints != 20 || season.LosePoints != -10 ||
		season.DefenseWinPoints != 5 || season.DefenseDailyCap != 50 {
		return fmt.Errorf("create arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, season)
	}
	var disabled arenaSeason
	resp, err = reviewer.do(http.MethodPost,
		fmt.Sprintf("/api/v1/admin/arena/seasons/%d/status", season.SeasonID),
		map[string]any{"status": "disabled"}, &disabled)
	if err != nil {
		return err
	}
	if resp.Code != 0 || disabled.Status != "disabled" {
		return fmt.Errorf("disable arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, disabled)
	}
	var enabled arenaSeason
	resp, err = reviewer.do(http.MethodPost,
		fmt.Sprintf("/api/v1/admin/arena/seasons/%d/status", season.SeasonID),
		map[string]any{"status": "active"}, &enabled)
	if err != nil {
		return err
	}
	if resp.Code != 0 || enabled.Status != "active" {
		return fmt.Errorf("re-enable arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, enabled)
	}
	var activeList struct {
		Seasons []arenaSeason `json:"seasons"`
	}
	resp, err = reviewer.do(http.MethodGet, "/api/v1/admin/arena/seasons?active_only=true", nil, &activeList)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list arena seasons: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundSeason := false
	for _, s := range activeList.Seasons {
		if s.SeasonID == season.SeasonID {
			foundSeason = true
			break
		}
	}
	if !foundSeason {
		return fmt.Errorf("arena season %d missing from active list", season.SeasonID)
	}
	fmt.Printf("50. arena season admin ok: season_id=%d defaults win=+%d lose=%d def=+%d cap=%d\n",
		season.SeasonID, season.WinPoints, season.LosePoints, season.DefenseWinPoints, season.DefenseDailyCap)

	// 功能开关经网关短缓存生效；用不创建防守/积分的战报接口轮询等待放量。
	lastFlagErr := ""
	if err := waitUntil(15*time.Second, func() (bool, error) {
		var dummy struct{}
		r, e := c.do(http.MethodGet,
			fmt.Sprintf("/api/v1/arena/reports?season_id=%d", season.SeasonID), nil, &dummy)
		if e != nil {
			lastFlagErr = e.Error()
			return false, nil
		}
		if r.Code == 0 {
			return true, nil
		}
		lastFlagErr = fmt.Sprintf("code=%d msg=%s", r.Code, r.Msg)
		return false, nil
	}); err != nil {
		return fmt.Errorf("arena.pvp flag not effective: %v (last=%s)", err, lastFlagErr)
	}

	// 双方保存防守阵容：客户端伪造主玩家塔等级 99，响应必须回填库存真实等级 2。
	var mainDef arenaDefense
	resp, err = c.do(http.MethodPost, "/api/v1/arena/defense", map[string]any{
		"season_id": season.SeasonID, "stage_id": 1,
		"towers":    []map[string]any{{"slot_id": 0, "tower_id": 1, "level": 99}},
		"skill_ids": []int32{},
	}, &mainDef)
	if err != nil {
		return err
	}
	if resp.Code != 0 || mainDef.Version != 1 || len(mainDef.Towers) != 1 ||
		mainDef.Towers[0].SlotID != 0 || mainDef.Towers[0].TowerID != 1 || mainDef.Towers[0].Level != 2 {
		return fmt.Errorf("save main defense: code=%d msg=%s data=%+v", resp.Code, resp.Msg, mainDef)
	}
	var otherDef arenaDefense
	resp, err = other.do(http.MethodPost, "/api/v1/arena/defense", map[string]any{
		"season_id": season.SeasonID, "stage_id": 1,
		"towers":    []map[string]any{{"slot_id": 0, "tower_id": 1, "level": 99}},
		"skill_ids": []int32{},
	}, &otherDef)
	if err != nil {
		return err
	}
	if resp.Code != 0 || otherDef.Version != 1 || len(otherDef.Towers) != 1 ||
		otherDef.Towers[0].Level != 1 {
		return fmt.Errorf("save other defense: code=%d msg=%s data=%+v", resp.Code, resp.Msg, otherDef)
	}

	// 双方读取状态确保积分记录创建；主玩家初始 1000 分、每日 10 次、防守版本 1。
	var mainStatus arenaStatus
	resp, err = c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/status?season_id=%d", season.SeasonID), nil, &mainStatus)
	if err != nil {
		return err
	}
	if resp.Code != 0 || mainStatus.Rating.Rating != 1000 || mainStatus.Rating.PlayerID != mainPlayerID ||
		mainStatus.ChallengesUsed != 0 || mainStatus.ChallengesLeft != 10 ||
		mainStatus.Defense.Version != 1 || mainStatus.Defense.Towers[0].Level != 2 {
		return fmt.Errorf("main arena status: code=%d msg=%s data=%+v", resp.Code, resp.Msg, mainStatus)
	}
	var otherStatus arenaStatus
	resp, err = other.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/status?season_id=%d", season.SeasonID), nil, &otherStatus)
	if err != nil {
		return err
	}
	if resp.Code != 0 || otherStatus.Rating.Rating != 1000 || otherStatus.Defense.Version != 1 {
		return fmt.Errorf("other arena status: code=%d msg=%s data=%+v", resp.Code, resp.Msg, otherStatus)
	}
	fmt.Println("51. arena defense snapshot & status ok: fake level=99 -> inventory level, rating=1000")

	// 对手列表包含 other 且展示其真实防守塔等级。
	var opponents struct {
		SeasonID  int64 `json:"season_id"`
		Opponents []struct {
			PlayerID       int64               `json:"player_id"`
			Nickname       string              `json:"nickname"`
			Rating         int32               `json:"rating"`
			Rank           int32               `json:"rank"`
			DefenseVersion int32               `json:"defense_version"`
			Towers         []arenaDefenseTower `json:"towers"`
		} `json:"opponents"`
	}
	resp, err = c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/opponents?season_id=%d&limit=10", season.SeasonID), nil, &opponents)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list arena opponents: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundOpponent := false
	for _, op := range opponents.Opponents {
		if op.PlayerID == mainPlayerID {
			return fmt.Errorf("arena opponent list should exclude self")
		}
		if op.PlayerID == otherPlayerID {
			foundOpponent = true
			if len(op.Towers) != 1 || op.Towers[0].Level != 1 || op.DefenseVersion != 1 || op.Rating != 1000 {
				return fmt.Errorf("arena opponent detail unexpected: %+v", op)
			}
		}
	}
	if !foundOpponent {
		return fmt.Errorf("arena opponent %d missing from list: %+v", otherPlayerID, opponents.Opponents)
	}

	// 发起挑战：服务端生成 seed 与有效配置（Mode=arena，含对手防守快照）。
	var start struct {
		ChallengeID   int64          `json:"challenge_id"`
		BattleID      string         `json:"battle_id"`
		Seed          uint64         `json:"seed"`
		ConfigJSON    string         `json:"config_json"`
		ConfigVersion int32          `json:"config_version"`
		EngineVersion int32          `json:"engine_version"`
		Challenge     arenaChallenge `json:"challenge"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/arena/challenges", map[string]any{
		"season_id": season.SeasonID, "opponent_id": otherPlayerID,
	}, &start)
	if err != nil {
		return err
	}
	if resp.Code != 0 || start.ChallengeID <= 0 || start.BattleID == "" ||
		start.Seed == 0 || start.ConfigJSON == "" || start.Challenge.Status != "pending" {
		return fmt.Errorf("start arena challenge: code=%d msg=%s data=%+v", resp.Code, resp.Msg, start)
	}
	var cfg engine.Config
	if err := json.Unmarshal([]byte(start.ConfigJSON), &cfg); err != nil {
		return fmt.Errorf("parse arena config: %w", err)
	}
	if cfg.Mode != engine.ModeArena || cfg.Arena == nil || len(cfg.Arena.DefenderTowers) != 1 ||
		cfg.Arena.DefenderTowers[0].Level != 1 || len(cfg.Arena.AttackerUnits) == 0 {
		return fmt.Errorf("arena effective config unexpected: mode=%s arena=%+v", cfg.Mode, cfg.Arena)
	}
	unitID := cfg.Arena.AttackerUnits[0].EnemyID
	// 每 5 tick 部署一次兵种，100 个操作覆盖 500 tick，军费足够并可持续补兵。
	actions := make([]engine.Action, 0, 100)
	for i := 0; i < 100; i++ {
		actions = append(actions, engine.Action{
			Tick: int32(i * 5), Type: engine.ActionDeploy, Param: unitID, SlotID: 0,
		})
	}
	result := engine.Run(start.Seed, cfg, actions)
	if !result.Won || result.DestroyedTowers < 1 || result.DefenseBaseHP != 0 {
		return fmt.Errorf("arena local simulation expected win: %+v", result)
	}
	// 服务端强制 1 秒最短战斗时长。
	time.Sleep(1100 * time.Millisecond)
	var settleReply struct {
		Verified        bool  `json:"verified"`
		Stars           int32 `json:"stars"`
		Won             bool  `json:"won"`
		DestroyedTowers int32 `json:"destroyed_towers"`
		DefenseBaseHP   int64 `json:"defense_base_hp"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id": start.BattleID, "actions": actions, "claimed_result": result,
	}, &settleReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !settleReply.Verified || !settleReply.Won || settleReply.Stars != 3 ||
		settleReply.DestroyedTowers != result.DestroyedTowers || settleReply.DefenseBaseHP != 0 {
		return fmt.Errorf("settle arena battle: code=%d msg=%s data=%+v result=%+v",
			resp.Code, resp.Msg, settleReply, result)
	}

	// 等待 arena 消费 arena.challenge_settled 异步写入挑战结果、积分与排行。
	var settled arenaChallenge
	lastChallenge := ""
	if err := waitUntil(15*time.Second, func() (bool, error) {
		var ch arenaChallenge
		r, e := c.do(http.MethodGet,
			fmt.Sprintf("/api/v1/arena/challenges/%d", start.ChallengeID), nil, &ch)
		if e != nil {
			lastChallenge = e.Error()
			return false, nil
		}
		if r.Code != 0 {
			lastChallenge = fmt.Sprintf("code=%d msg=%s", r.Code, r.Msg)
			return false, nil
		}
		if ch.Status == "settled" {
			settled = ch
			return true, nil
		}
		if ch.Status == "failed" {
			lastChallenge = fmt.Sprintf("challenge failed: %+v", ch)
			return false, fmt.Errorf("arena challenge settled as failed: %+v", ch)
		}
		lastChallenge = fmt.Sprintf("status=%s", ch.Status)
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait arena challenge settled: %v (last=%s)", err, lastChallenge)
	}
	if !settled.AttackerWon || settled.DestroyedTowers != result.DestroyedTowers ||
		settled.DefenseBaseHP != 0 || settled.AttackerRatingDelta != 20 || settled.DefenderRatingDelta != 0 {
		return fmt.Errorf("settled arena challenge unexpected: %+v", settled)
	}

	// 积分：主玩家 1020 第一名、每日已用 1 剩 9 次；防守方输掉防守不加分。
	var afterStatus arenaStatus
	resp, err = c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/status?season_id=%d", season.SeasonID), nil, &afterStatus)
	if err != nil {
		return err
	}
	if resp.Code != 0 || afterStatus.Rating.Rating != 1020 || afterStatus.Rating.Wins != 1 ||
		afterStatus.Rating.Rank != 1 || afterStatus.ChallengesUsed != 1 || afterStatus.ChallengesLeft != 9 {
		return fmt.Errorf("arena status after win unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, afterStatus)
	}
	var otherAfter arenaStatus
	resp, err = other.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/status?season_id=%d", season.SeasonID), nil, &otherAfter)
	if err != nil {
		return err
	}
	if resp.Code != 0 || otherAfter.Rating.Rating != 1000 || otherAfter.Rating.DefenseLosses != 1 {
		return fmt.Errorf("defender arena status unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, otherAfter)
	}
	var rank struct {
		SeasonID   int64 `json:"season_id"`
		SelfRank   int32 `json:"self_rank"`
		SelfRating int32 `json:"self_rating"`
		Entries    []struct {
			PlayerID int64 `json:"player_id"`
			Rating   int32 `json:"rating"`
			Rank     int32 `json:"rank"`
		} `json:"entries"`
	}
	resp, err = c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/rank?season_id=%d&limit=10", season.SeasonID), nil, &rank)
	if err != nil {
		return err
	}
	if resp.Code != 0 || rank.SelfRank != 1 || rank.SelfRating != 1020 || len(rank.Entries) < 2 ||
		rank.Entries[0].PlayerID != mainPlayerID || rank.Entries[0].Rating != 1020 {
		return fmt.Errorf("arena rank unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, rank)
	}

	// 战报：进攻方与防守方都能查到同一场挑战，角色过滤生效。
	checkReport := func(cl *client, role string) error {
		var reports struct {
			Reports []arenaChallenge `json:"reports"`
		}
		r, e := cl.do(http.MethodGet, fmt.Sprintf(
			"/api/v1/arena/reports?season_id=%d&role=%s&limit=10", season.SeasonID, role), nil, &reports)
		if e != nil {
			return e
		}
		if r.Code != 0 {
			return fmt.Errorf("list arena reports role=%s: code=%d msg=%s", role, r.Code, r.Msg)
		}
		for _, rp := range reports.Reports {
			if rp.ChallengeID == start.ChallengeID && rp.Status == "settled" && rp.AttackerWon {
				return nil
			}
		}
		return fmt.Errorf("arena report role=%s missing challenge %d: %+v", role, start.ChallengeID, reports.Reports)
	}
	if err := checkReport(c, "attacker"); err != nil {
		return err
	}
	if err := checkReport(other, "defender"); err != nil {
		return err
	}
	fmt.Printf("52. arena challenge win settled ok: challenge=%d ticks=%d towers=%d rating=1000->1020 rank=1\n",
		start.ChallengeID, result.Ticks, result.DestroyedTowers)

	// 篡改结果：竞技场强制完整重放必须拒绝，网关返回校验失败，挑战收敛为 failed 且积分不变。
	var badStart struct {
		ChallengeID int64  `json:"challenge_id"`
		BattleID    string `json:"battle_id"`
		Seed        uint64 `json:"seed"`
		ConfigJSON  string `json:"config_json"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/arena/challenges", map[string]any{
		"season_id": season.SeasonID, "opponent_id": otherPlayerID,
	}, &badStart)
	if err != nil {
		return err
	}
	if resp.Code != 0 || badStart.ChallengeID <= 0 || badStart.ConfigJSON == "" {
		return fmt.Errorf("start tampered arena challenge: code=%d msg=%s data=%+v", resp.Code, resp.Msg, badStart)
	}
	var badCfg engine.Config
	if err := json.Unmarshal([]byte(badStart.ConfigJSON), &badCfg); err != nil {
		return fmt.Errorf("parse tampered arena config: %w", err)
	}
	badResult := engine.Run(badStart.Seed, badCfg, actions)
	tampered := badResult
	tampered.Ticks++
	time.Sleep(1100 * time.Millisecond)
	var tamperedReply struct {
		Verified bool `json:"verified"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id": badStart.BattleID, "actions": actions, "claimed_result": tampered,
	}, &tamperedReply)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("tampered arena result was accepted: %+v", tamperedReply)
	}
	tamperedCode, tamperedMsg := resp.Code, resp.Msg
	lastFailed := ""
	if err := waitUntil(15*time.Second, func() (bool, error) {
		var ch arenaChallenge
		r, e := c.do(http.MethodGet,
			fmt.Sprintf("/api/v1/arena/challenges/%d", badStart.ChallengeID), nil, &ch)
		if e != nil {
			lastFailed = e.Error()
			return false, nil
		}
		if r.Code != 0 {
			lastFailed = fmt.Sprintf("code=%d msg=%s", r.Code, r.Msg)
			return false, nil
		}
		if ch.Status == "failed" {
			return true, nil
		}
		lastFailed = fmt.Sprintf("status=%s", ch.Status)
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait tampered arena challenge failed: %v (last=%s)", err, lastFailed)
	}
	var afterReject arenaStatus
	resp, err = c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/arena/status?season_id=%d", season.SeasonID), nil, &afterReject)
	if err != nil {
		return err
	}
	if resp.Code != 0 || afterReject.Rating.Rating != 1020 || afterReject.ChallengesUsed != 2 {
		return fmt.Errorf("arena rating changed after rejected challenge: code=%d msg=%s data=%+v",
			resp.Code, resp.Msg, afterReject)
	}
	fmt.Printf("53. arena tampered settle rejected ok: code=%d msg=%s, challenge failed, rating stays 1020\n",
		tamperedCode, tamperedMsg)

	// 管理端结算一个已到期赛季，重复结算幂等。
	var ended arenaSeason
	resp, err = reviewer.do(http.MethodPost, "/api/v1/admin/arena/seasons", map[string]any{
		"name":     fmt.Sprintf("smoke-arena-ended-%d", ts),
		"start_at": now - 7200, "end_at": now - 3600, "stage_id": 1,
	}, &ended)
	if err != nil {
		return err
	}
	if resp.Code != 0 || ended.SeasonID <= 0 || ended.Status != "active" {
		return fmt.Errorf("create ended arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, ended)
	}
	var settleSeason struct {
		OK           bool   `json:"ok"`
		Rewarded     int32  `json:"rewarded"`
		SnapshotRows int32  `json:"snapshot_rows"`
		Reason       string `json:"reason"`
	}
	resp, err = reviewer.do(http.MethodPost,
		fmt.Sprintf("/api/v1/admin/arena/seasons/%d/settle", ended.SeasonID),
		map[string]any{}, &settleSeason)
	if err != nil {
		return err
	}
	// 后台结算任务每 5 秒扫描到期赛季，可能先于手动结算完成；两种结果都视为成功收敛。
	if resp.Code != 0 || !settleSeason.OK ||
		(settleSeason.Reason != "" && settleSeason.Reason != "already settled") {
		return fmt.Errorf("settle ended arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, settleSeason)
	}
	var settleAgain struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}
	resp, err = reviewer.do(http.MethodPost,
		fmt.Sprintf("/api/v1/admin/arena/seasons/%d/settle", ended.SeasonID),
		map[string]any{}, &settleAgain)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !settleAgain.OK || settleAgain.Reason != "already settled" {
		return fmt.Errorf("repeat settle ended arena season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, settleAgain)
	}

	// 审计：创建/启停/结算都由真实会话管理员落库（operator_id>0）且带请求参数。
	for _, ck := range []struct {
		action string
		params string
	}{
		{"arena.season.create", `"stage_id"`},
		{"arena.season.status", `"status":"disabled"`},
		{"arena.season.settle", `"snapshot_rows"`},
	} {
		if err := assertSocialAudit(reviewer, ck.action, reviewerName, ck.params); err != nil {
			return fmt.Errorf("arena audit %s: %w", ck.action, err)
		}
	}
	fmt.Printf("54. arena season settlement & audit ok: ended season settled idempotently, operator=%s\n", reviewerName)
	return nil
}
