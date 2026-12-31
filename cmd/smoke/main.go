// smoke 是端到端冒烟客户端：模拟真实客户端走完
// 游客登录 → 玩家资料 → 开局 → 本地引擎模拟 → 结算校验 → outbox/broker 异步发奖/排行 →
// 篡改被拒 + 风控事件 → 下单 → Mock 支付回调 → wallet 金币直充 → 到账邮件（仅道具）→
// 领取奖励 → 背包/防御塔到账。
//
// 用法（需先启动中间件与服务，详见 README）：
//
//	go run ./cmd/smoke -gateway http://127.0.0.1:8080
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"ngame/engine"
)

type apiResp struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type client struct {
	base  string
	hc    *http.Client
	token string
	admin string
}

func (c *client) do(method, path string, body any, out any) (*apiResp, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.admin != "" {
		req.Header.Set("X-Admin-Token", c.admin)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var ar apiResp
	if err := json.Unmarshal(raw, &ar); err != nil {
		return nil, fmt.Errorf("decode response (status=%d body=%s): %w", resp.StatusCode, string(raw), err)
	}
	if out != nil && len(ar.Data) > 0 {
		if err := json.Unmarshal(ar.Data, out); err != nil {
			return nil, fmt.Errorf("decode data: %w", err)
		}
	}
	return &ar, nil
}

type startData struct {
	BattleID      string `json:"battle_id"`
	Seed          uint64 `json:"seed"`
	ConfigVersion int32  `json:"config_version"`
	EngineVersion int32  `json:"engine_version"`
	ConfigJSON    string `json:"config_json"`
}

type stageCatalogItem struct {
	StageID           int32    `json:"stage_id"`
	Name              string   `json:"name"`
	ChapterID         int32    `json:"chapter_id"`
	UnlockPrevStageID int32    `json:"unlock_prev_stage_id"`
	UnlockPrevStars   int32    `json:"unlock_prev_stars"`
	Unlocked          bool     `json:"unlocked"`
	Stars             int32    `json:"stars"`
	RewardClaimable   bool     `json:"reward_claimable"`
	ClaimableRewards  []string `json:"claimable_rewards"`
}

type stageCatalog struct {
	Stages []stageCatalogItem `json:"stages"`
}

type announcementList struct {
	Announcements []struct {
		ID      int64  `json:"id"`
		Title   string `json:"title"`
		Channel string `json:"channel"`
		Pinned  bool   `json:"pinned"`
	} `json:"announcements"`
}

// hasAnnouncement 判断公告是否存在于列表；冒烟复用本地库，不按总数断言以免受历史公告影响。
func hasAnnouncement(list announcementList, id int64) bool {
	for _, a := range list.Announcements {
		if a.ID == id {
			return true
		}
	}
	return false
}

// fetchStages 查询关卡目录（含玩家解锁与可领奖状态）。
func fetchStages(c *client) (*stageCatalog, error) {
	var catalog stageCatalog
	resp, err := c.do(http.MethodGet, "/api/v1/stages", nil, &catalog)
	if err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("list stages: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return &catalog, nil
}

// findStage 按关卡 ID 查找目录项。
func findStage(catalog *stageCatalog, stageID int32) *stageCatalogItem {
	for i := range catalog.Stages {
		if catalog.Stages[i].StageID == stageID {
			return &catalog.Stages[i]
		}
	}
	return nil
}

func main() {
	gateway := flag.String("gateway", "http://127.0.0.1:8080", "gateway base url")
	device := flag.String("device", fmt.Sprintf("smoke-%d", time.Now().UnixNano()), "guest device id")
	adminToken := flag.String("admin-token", "ngame-admin-token", "admin api token")
	flag.Parse()

	c := &client{base: *gateway, hc: &http.Client{Timeout: 15 * time.Second}, admin: *adminToken}
	if err := run(c, *device); err != nil {
		fmt.Fprintln(os.Stderr, "SMOKE FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("SMOKE PASSED")
}

func run(c *client, device string) error {
	// 1. 游客登录
	var login struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err := c.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{"device_id": device}, &login)
	if err != nil {
		return err
	}
	if resp.Code != 0 || login.Token == "" {
		return fmt.Errorf("guest login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	c.token = login.Token
	fmt.Printf("1. guest login ok: player_id=%d\n", login.PlayerID)

	// 1.1 上报在线心跳，供后续在线人数聚合统计使用
	var heartbeat struct {
		Ok       bool `json:"ok"`
		Recorded bool `json:"recorded"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/presence/heartbeat", nil, &heartbeat)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !heartbeat.Ok || !heartbeat.Recorded {
		return fmt.Errorf("presence heartbeat: code=%d msg=%s recorded=%v", resp.Code, resp.Msg, heartbeat.Recorded)
	}
	fmt.Printf("1.1 presence heartbeat ok: recorded=%v\n", heartbeat.Recorded)

	// 2. 查询玩家资料
	var profile struct {
		PlayerID int64 `json:"player_id"`
		Gold     int64 `json:"gold"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/player/profile", nil, &profile)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("get profile: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Printf("2. profile ok: player_id=%d gold=%d\n", profile.PlayerID, profile.Gold)

	// 3. 开局，拿 seed 与关卡配置
	start, err := startBattleStage(c, 1)
	if err != nil {
		return err
	}
	if start.EngineVersion != engine.EngineVersionLegacy {
		return fmt.Errorf("legacy stage engine_version=%d, want %d", start.EngineVersion, engine.EngineVersionLegacy)
	}
	fmt.Printf("3. battle start ok: battle_id=%s config_version=%d engine_version=%d\n",
		start.BattleID, start.ConfigVersion, start.EngineVersion)

	// 4. 本地引擎模拟
	var cfg engine.Config
	if err := json.Unmarshal([]byte(start.ConfigJSON), &cfg); err != nil {
		return fmt.Errorf("parse stage config: %w", err)
	}
	actions := sampleActions()
	result := engine.Run(start.Seed, cfg, actions)
	fmt.Printf("4. local simulate ok: won=%v stars=%d ticks=%d base_hp=%d\n", result.Won, result.Stars, result.Ticks, result.BaseHP)

	// 服务端要求战斗耗时 >= 1 秒
	time.Sleep(1100 * time.Millisecond)

	// 5. 诚实上报，服务端重放校验应通过
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      start.BattleID,
		"actions":        actions,
		"claimed_result": result,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("settle honest: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Println("5. settle verified ok")

	// 6. 等待消息队列异步发奖与更新排行（NATS 通常 1s 内完成，Kafka 首次消费需等待 rebalance）
	var profile2 struct {
		Gold int64 `json:"gold"`
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		resp, err = c.do(http.MethodGet, "/api/v1/player/profile", nil, &profile2)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("get profile after settle: code=%d msg=%s", resp.Code, resp.Msg)
		}
		if profile2.Gold > profile.Gold || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if profile2.Gold <= profile.Gold {
		return fmt.Errorf("reward not credited: before=%d after=%d", profile.Gold, profile2.Gold)
	}
	fmt.Printf("6. async reward ok: gold %d -> %d\n", profile.Gold, profile2.Gold)

	var rank struct {
		Entries []struct {
			PlayerID int64 `json:"player_id"`
			Score    int32 `json:"score"`
		} `json:"entries"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/rank/1", nil, &rank)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("get rank: code=%d msg=%s", resp.Code, resp.Msg)
	}
	if len(rank.Entries) == 0 {
		return fmt.Errorf("rank is empty after settle")
	}
	fmt.Printf("7. rank ok: entries=%d\n", len(rank.Entries))

	// 8. 篡改结果应被服务端拒绝
	start2, err := startBattle(c)
	if err != nil {
		return err
	}
	var cfg2 engine.Config
	if err := json.Unmarshal([]byte(start2.ConfigJSON), &cfg2); err != nil {
		return fmt.Errorf("parse stage config: %w", err)
	}
	result2 := engine.Run(start2.Seed, cfg2, actions)
	tampered := result2
	tampered.Ticks += 999
	time.Sleep(1100 * time.Millisecond)

	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      start2.BattleID,
		"actions":        actions,
		"claimed_result": tampered,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("tampered result was accepted")
	}
	fmt.Printf("8. tampered settle rejected as expected: code=%d msg=%s\n", resp.Code, resp.Msg)

	// 9. 管理端应能查到本次风控事件
	var riskResp struct {
		Events []struct {
			EventType string `json:"event_type"`
			PlayerID  int64  `json:"player_id"`
			BattleID  string `json:"battle_id"`
		} `json:"events"`
	}
	resp, err = c.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/risk-events?player_id=%d", login.PlayerID), nil, &riskResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("list risk events: code=%d msg=%s", resp.Code, resp.Msg)
	}
	foundMismatch := false
	for _, e := range riskResp.Events {
		if e.EventType == "result_mismatch" && e.BattleID == start2.BattleID {
			foundMismatch = true
			break
		}
	}
	if !foundMismatch {
		return fmt.Errorf("risk event result_mismatch not found for battle %s", start2.BattleID)
	}
	fmt.Printf("9. risk events ok: events=%d\n", len(riskResp.Events))

	// 10. 下单 + Mock 支付回调
	var order struct {
		OrderID string `json:"order_id"`
		Amount  int64  `json:"amount"`
		Gold    int64  `json:"gold"`
		Status  string `json:"status"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/payment/order", map[string]any{"product_id": "gold_100"}, &order)
	if err != nil {
		return err
	}
	if resp.Code != 0 || order.OrderID == "" || order.Status != "created" {
		return fmt.Errorf("create order: code=%d msg=%s status=%s", resp.Code, resp.Msg, order.Status)
	}
	var pay struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/payment/mock/pay", map[string]any{"order_id": order.OrderID}, &pay)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !pay.OK || pay.Status != "delivered" {
		return fmt.Errorf("mock pay: code=%d msg=%s status=%s", resp.Code, resp.Msg, pay.Status)
	}
	fmt.Printf("10. payment ok: order=%s amount=%d status=%s\n", order.OrderID, order.Amount, pay.Status)

	// 10.1 金币在支付回调时直接进入 wallet 账本
	var wallet struct {
		Balance int64 `json:"balance"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/wallet/balance", nil, &wallet)
	if err != nil {
		return err
	}
	if resp.Code != 0 || wallet.Balance != profile2.Gold+order.Gold {
		return fmt.Errorf("wallet balance mismatch after payment: want=%d got=%d code=%d msg=%s",
			profile2.Gold+order.Gold, wallet.Balance, resp.Code, resp.Msg)
	}
	fmt.Printf("10.1 wallet credited directly: gold %d -> %d\n", profile2.Gold, wallet.Balance)

	// 11. 重复支付回调必须幂等（订单已是 delivered），且不得重复入账金币
	resp, err = c.do(http.MethodPost, "/api/v1/payment/mock/pay", map[string]any{"order_id": order.OrderID}, &pay)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !pay.OK || pay.Status != "delivered" {
		return fmt.Errorf("duplicate mock pay not idempotent: code=%d msg=%s status=%s", resp.Code, resp.Msg, pay.Status)
	}
	var wallet2 struct {
		Balance int64 `json:"balance"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/wallet/balance", nil, &wallet2)
	if err != nil {
		return err
	}
	if resp.Code != 0 || wallet2.Balance != wallet.Balance {
		return fmt.Errorf("duplicate payment credited twice: before=%d after=%d code=%d msg=%s",
			wallet.Balance, wallet2.Balance, resp.Code, resp.Msg)
	}

	// 12. 等待消费 payment.succeeded 发放到账邮件（只含附赠道具，金币已直接入账）
	var mails struct {
		Mails []struct {
			ID      int64  `json:"id"`
			Title   string `json:"title"`
			Gold    int64  `json:"gold"`
			ItemID  int32  `json:"item_id"`
			Claimed bool   `json:"claimed"`
		} `json:"mails"`
	}
	var mailID, mailGold int64
	deadline = time.Now().Add(8 * time.Second)
	for {
		resp, err = c.do(http.MethodGet, "/api/v1/mails", nil, &mails)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("list mails: code=%d msg=%s", resp.Code, resp.Msg)
		}
		for _, m := range mails.Mails {
			if !m.Claimed && m.Title == "充值到账" {
				mailID = m.ID
				mailGold = m.Gold
				break
			}
		}
		if mailID != 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if mailID == 0 {
		return fmt.Errorf("payment mail not delivered: %+v", mails.Mails)
	}
	if mailGold != 0 {
		return fmt.Errorf("payment mail should not contain gold: gold=%d", mailGold)
	}
	fmt.Printf("12. payment mail delivered: mail_id=%d (item only)\n", mailID)

	// 13. 领取邮件：只发放附赠道具，金币余额保持不变
	var claim struct {
		OK        bool  `json:"ok"`
		Gold      int64 `json:"gold"`
		ItemID    int32 `json:"item_id"`
		ItemCount int64 `json:"item_count"`
	}
	resp, err = c.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/claim", mailID), map[string]any{}, &claim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !claim.OK || claim.Gold != 0 {
		return fmt.Errorf("claim mail: code=%d msg=%s data=%+v", resp.Code, resp.Msg, claim)
	}
	var wallet3 struct {
		Balance int64 `json:"balance"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/wallet/balance", nil, &wallet3)
	if err != nil {
		return err
	}
	if resp.Code != 0 || wallet3.Balance != wallet.Balance {
		return fmt.Errorf("mail claim changed gold: before=%d after=%d code=%d msg=%s",
			wallet.Balance, wallet3.Balance, resp.Code, resp.Msg)
	}
	fmt.Printf("13. mail claimed (item only): wallet gold unchanged=%d\n", wallet3.Balance)

	// 14. 重复领取应被拒绝且不重复发奖
	resp, err = c.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/claim", mailID), map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("duplicate mail claim was accepted")
	}

	// 15. 背包应收到附赠道具，防御塔接口可用
	var inv struct {
		Items []struct {
			ItemID int32 `json:"item_id"`
			Count  int64 `json:"count"`
		} `json:"items"`
	}
	// 邮件道具可能是异步最终一致发放（mail.async_item_grant=true 时通过 inventory.grant_requested
	// 事件由 inventory 消费落库），因此这里短轮询等待到账，兼容同步/异步两种配置。
	foundItem := false
	deadline = time.Now().Add(6 * time.Second)
	for {
		resp, err = c.do(http.MethodGet, "/api/v1/inventory", nil, &inv)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("get inventory: code=%d msg=%s", resp.Code, resp.Msg)
		}
		for _, it := range inv.Items {
			if it.ItemID == claim.ItemID && it.Count >= claim.ItemCount {
				foundItem = true
				break
			}
		}
		if foundItem || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !foundItem {
		return fmt.Errorf("mail item not credited into inventory: %+v", inv.Items)
	}
	var towers struct {
		Towers []any `json:"towers"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/towers", nil, &towers)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("get towers: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Printf("15. inventory ok: items=%d towers=%d\n", len(inv.Items), len(towers.Towers))

	// 16. 在线人数统计：等待一次后台聚合生成快照后，玩家接口与管理端接口都应可见
	var online struct {
		Online      int64  `json:"online"`
		TotalOnline int64  `json:"total_online"`
		Region      string `json:"region"`
		Peak        int64  `json:"peak"`
		UpdatedAtMs int64  `json:"updated_at_ms"`
		Stale       bool   `json:"stale"`
	}
	deadline = time.Now().Add(12 * time.Second)
	for {
		resp, err = c.do(http.MethodGet, "/api/v1/presence/online", nil, &online)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("get presence online: code=%d msg=%s", resp.Code, resp.Msg)
		}
		if !online.Stale && online.Online >= 1 && online.TotalOnline >= 1 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if online.Stale || online.Online < 1 || online.TotalOnline < 1 {
		return fmt.Errorf("presence online not ready: %+v", online)
	}

	var stats struct {
		TotalOnline int64 `json:"total_online"`
		Regions     []struct {
			Region string `json:"region"`
			Online int64  `json:"online"`
			Peak   int64  `json:"peak"`
		} `json:"regions"`
		UpdatedAtMs int64 `json:"updated_at_ms"`
		Stale       bool  `json:"stale"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/admin/presence/online", nil, &stats)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("get presence stats: code=%d msg=%s", resp.Code, resp.Msg)
	}
	if stats.Stale || stats.TotalOnline < 1 || len(stats.Regions) == 0 {
		return fmt.Errorf("presence stats invalid: %+v", stats)
	}
	fmt.Printf("16. presence ok: total=%d region=%s online=%d peak=%d\n",
		online.TotalOnline, online.Region, online.Online, online.Peak)

	// 17. 章节/关卡目录：返回配置关卡与章节排序；聚合玩家进度，第 1 关通关后第 2 关解锁、第 3 关仍锁定
	// 结算事件为异步消费，轮询等待目录中的解锁状态反映最新进度
	var catalog *stageCatalog
	deadline = time.Now().Add(6 * time.Second)
	for {
		catalog, err = fetchStages(c)
		if err != nil {
			return err
		}
		if len(catalog.Stages) >= 3 {
			if s2 := findStage(catalog, 2); s2 != nil && s2.Unlocked {
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(catalog.Stages) < 3 {
		return fmt.Errorf("stage catalog too short: %d", len(catalog.Stages))
	}
	s1, s2, s3 := findStage(catalog, 1), findStage(catalog, 2), findStage(catalog, 3)
	if s1 == nil || s2 == nil || s3 == nil || !s1.Unlocked || !s2.Unlocked || s3.Unlocked {
		return fmt.Errorf("stage unlock flags unexpected: s1=%+v s2=%+v s3=%+v", s1, s2, s3)
	}
	if !s1.RewardClaimable || len(s1.ClaimableRewards) < 2 {
		return fmt.Errorf("stage 1 should have claimable rewards: %+v", s1)
	}
	fmt.Printf("17. stage catalog ok: stages=%d unlocked=[1,2] locked=[3] claimable=%v\n",
		len(catalog.Stages), s1.ClaimableRewards)

	// 18. 进度查询：刚通关的 1 关应记录 3 星进度（异步事件可能稍晚，短轮询等待）
	var progress struct {
		Progresses []struct {
			StageID int32 `json:"stage_id"`
			Stars   int32 `json:"stars"`
		} `json:"progresses"`
		Claims []struct {
			StageID   int32  `json:"stage_id"`
			ClaimType string `json:"claim_type"`
		} `json:"claims"`
	}
	stage1Stars := int32(0)
	deadline = time.Now().Add(6 * time.Second)
	for {
		resp, err = c.do(http.MethodGet, "/api/v1/player/progress", nil, &progress)
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("get progress: code=%d msg=%s", resp.Code, resp.Msg)
		}
		stage1Stars = 0
		for _, pr := range progress.Progresses {
			if pr.StageID == 1 {
				stage1Stars = pr.Stars
			}
		}
		if stage1Stars >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if stage1Stars < 3 {
		return fmt.Errorf("stage 1 progress not updated: stars=%d", stage1Stars)
	}
	fmt.Printf("18. progress ok: stage1_stars=%d claims=%d\n", stage1Stars, len(progress.Claims))

	// 19. 未解锁关卡（第 3 关需要第 2 关 2 星）应被开局校验拒绝
	resp, err = c.do(http.MethodPost, "/api/v1/battle/start", map[string]any{"stage_id": 3}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("locked stage 3 battle start was accepted")
	}
	fmt.Printf("19. locked stage rejected as expected: code=%d msg=%s\n", resp.Code, resp.Msg)

	// 读取当前余额（金币/钻石均以 wallet 账本为准）
	type profileBalance struct {
		Gold    int64 `json:"gold"`
		Diamond int64 `json:"diamond"`
		Exp     int64 `json:"exp"`
	}
	readBalance := func() (profileBalance, error) {
		var pb profileBalance
		r, e := c.do(http.MethodGet, "/api/v1/player/profile", nil, &pb)
		if e != nil {
			return pb, e
		}
		if r.Code != 0 {
			return pb, fmt.Errorf("get profile: code=%d msg=%s", r.Code, r.Msg)
		}
		return pb, nil
	}
	before, err := readBalance()
	if err != nil {
		return err
	}

	// 20. 领取第 1 关首通奖励：金币、钻石与道具均入账；重复领取不重复发奖
	var stageClaim struct {
		OK        bool  `json:"ok"`
		Gold      int64 `json:"gold"`
		Diamond   int64 `json:"diamond"`
		Duplicate bool  `json:"duplicate"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/stages/1/rewards/claim", map[string]any{"claim_type": "first_clear"}, &stageClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !stageClaim.OK || stageClaim.Duplicate || stageClaim.Gold != 200 || stageClaim.Diamond != 10 {
		return fmt.Errorf("claim stage first_clear: code=%d msg=%s data=%+v", resp.Code, resp.Msg, stageClaim)
	}
	afterFirst, err := readBalance()
	if err != nil {
		return err
	}
	if afterFirst.Gold != before.Gold+200 || afterFirst.Diamond != before.Diamond+10 {
		return fmt.Errorf("stage first_clear balance mismatch: before=%+v after=%+v", before, afterFirst)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/stages/1/rewards/claim", map[string]any{"claim_type": "first_clear"}, &stageClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !stageClaim.OK || !stageClaim.Duplicate {
		return fmt.Errorf("duplicate stage claim should be idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, stageClaim)
	}
	afterDup, err := readBalance()
	if err != nil {
		return err
	}
	if afterDup.Gold != afterFirst.Gold || afterDup.Diamond != afterFirst.Diamond {
		return fmt.Errorf("duplicate stage claim changed balance: before=%+v after=%+v", afterFirst, afterDup)
	}
	fmt.Printf("20. stage first_clear claim ok: gold %d -> %d diamond %d -> %d\n",
		before.Gold, afterFirst.Gold, before.Diamond, afterFirst.Diamond)

	// 21. 领取 3 星宝箱奖励
	resp, err = c.do(http.MethodPost, "/api/v1/stages/1/rewards/claim", map[string]any{"claim_type": "stars_3"}, &stageClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !stageClaim.OK || stageClaim.Duplicate || stageClaim.Gold != 100 || stageClaim.Diamond != 5 {
		return fmt.Errorf("claim stage stars_3: code=%d msg=%s data=%+v", resp.Code, resp.Msg, stageClaim)
	}
	afterStars, err := readBalance()
	if err != nil {
		return err
	}
	if afterStars.Gold != afterFirst.Gold+100 || afterStars.Diamond != afterFirst.Diamond+5 {
		return fmt.Errorf("stage stars_3 balance mismatch: before=%+v after=%+v", afterFirst, afterStars)
	}
	fmt.Printf("21. stage stars_3 claim ok: gold -> %d diamond -> %d\n", afterStars.Gold, afterStars.Diamond)

	// 21.1 首通与 3 星奖励均已领取，目录中第 1 关不再显示可领奖
	catalog, err = fetchStages(c)
	if err != nil {
		return err
	}
	if s1 = findStage(catalog, 1); s1 == nil || s1.RewardClaimable || len(s1.ClaimableRewards) != 0 {
		return fmt.Errorf("stage 1 rewards should not be claimable after claim: %+v", s1)
	}
	fmt.Printf("21.1 stage catalog rewards claimed state ok\n")

	// 22. 解锁并升级防御塔：首次解锁到 1 级，再升到 2 级；重复 biz_id 幂等
	var towerUp struct {
		OK        bool   `json:"ok"`
		Level     int32  `json:"level"`
		Cost      int64  `json:"cost"`
		Currency  string `json:"currency"`
		Duplicate bool   `json:"duplicate"`
	}
	bizUnlock := fmt.Sprintf("smoke-tower-unlock-%d", login.PlayerID)
	resp, err = c.do(http.MethodPost, "/api/v1/towers/1/upgrade", map[string]any{"biz_id": bizUnlock}, &towerUp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !towerUp.OK || towerUp.Level != 1 || towerUp.Cost != 0 || towerUp.Duplicate {
		return fmt.Errorf("unlock tower: code=%d msg=%s data=%+v", resp.Code, resp.Msg, towerUp)
	}
	bizLevel2 := fmt.Sprintf("smoke-tower-l2-%d", login.PlayerID)
	resp, err = c.do(http.MethodPost, "/api/v1/towers/1/upgrade", map[string]any{"biz_id": bizLevel2}, &towerUp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !towerUp.OK || towerUp.Level != 2 || towerUp.Cost != 100 || towerUp.Duplicate {
		return fmt.Errorf("upgrade tower to l2: code=%d msg=%s data=%+v", resp.Code, resp.Msg, towerUp)
	}
	afterTower, err := readBalance()
	if err != nil {
		return err
	}
	if afterTower.Gold != afterStars.Gold-100 {
		return fmt.Errorf("tower upgrade cost mismatch: want=%d got=%d", afterStars.Gold-100, afterTower.Gold)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/towers/1/upgrade", map[string]any{"biz_id": bizLevel2}, &towerUp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !towerUp.OK || !towerUp.Duplicate || towerUp.Level != 2 || towerUp.Cost != 100 {
		return fmt.Errorf("duplicate tower upgrade not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, towerUp)
	}
	afterTowerDup, err := readBalance()
	if err != nil {
		return err
	}
	if afterTowerDup.Gold != afterTower.Gold {
		return fmt.Errorf("duplicate tower upgrade charged twice: before=%d after=%d", afterTower.Gold, afterTowerDup.Gold)
	}
	fmt.Printf("22. tower unlock+upgrade ok: level=%d cost=%d gold -> %d\n", towerUp.Level, towerUp.Cost, afterTower.Gold)

	// 23. 有效配置：开局下发的配置应包含塔等级成长，客户端重放结算可通过服务端校验
	var baseCfg engine.Config
	if err := json.Unmarshal([]byte(start.ConfigJSON), &baseCfg); err != nil {
		return fmt.Errorf("parse base stage config: %w", err)
	}
	effStart, err := startBattle(c)
	if err != nil {
		return err
	}
	var effCfg engine.Config
	if err := json.Unmarshal([]byte(effStart.ConfigJSON), &effCfg); err != nil {
		return fmt.Errorf("parse effective stage config: %w", err)
	}
	baseTowerDamage := int64(0)
	effTowerDamage := int64(0)
	for _, t := range baseCfg.Towers {
		if t.ID == 1 {
			baseTowerDamage = t.Damage
		}
	}
	for _, t := range effCfg.Towers {
		if t.ID == 1 {
			effTowerDamage = t.Damage
		}
	}
	if baseTowerDamage <= 0 || effTowerDamage <= baseTowerDamage {
		return fmt.Errorf("effective config missing tower growth: base=%d effective=%d", baseTowerDamage, effTowerDamage)
	}
	effActions := sampleActions()
	effResult := engine.Run(effStart.Seed, effCfg, effActions)
	time.Sleep(1100 * time.Millisecond)
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      effStart.BattleID,
		"actions":        effActions,
		"claimed_result": effResult,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("effective config replay settle failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Printf("23. effective config replay ok: tower1 damage %d -> %d\n", baseTowerDamage, effTowerDamage)

	// 等待本次有效配置结算的异步奖励到账后再继续，避免余额断言受异步发奖干扰
	preShop, err := readBalance()
	if err != nil {
		return err
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		cur, e := readBalance()
		if e != nil {
			return e
		}
		if cur.Gold > preShop.Gold || time.Now().After(deadline) {
			preShop = cur
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 24. 商店商品列表：每日限购商品剩余 3 次，不限购商品剩余 -1
	var products struct {
		Products []struct {
			ProductID string `json:"product_id"`
			Currency  string `json:"currency"`
			Price     int64  `json:"price"`
			LimitType string `json:"limit_type"`
			Remaining int32  `json:"remaining"`
		} `json:"products"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/shop/products", nil, &products)
	if err != nil {
		return err
	}
	if resp.Code != 0 || len(products.Products) < 3 {
		return fmt.Errorf("list shop products: code=%d msg=%s count=%d", resp.Code, resp.Msg, len(products.Products))
	}
	remainingOf := func(id string) int32 {
		for _, p := range products.Products {
			if p.ProductID == id {
				return p.Remaining
			}
		}
		return -999
	}
	if remainingOf("gold_item_box") != 3 || remainingOf("material_pack") != -1 || remainingOf("diamond_item_box") != 2 {
		return fmt.Errorf("unexpected shop remaining: %+v", products.Products)
	}
	fmt.Printf("24. shop products ok: count=%d\n", len(products.Products))

	// 25. 购买金币商品：扣金币、发道具，重复 biz_id 幂等；达到每日限购后拒绝
	buyBox := func(bizID string) (*apiResp, error) {
		var reply struct {
			OK        bool   `json:"ok"`
			OrderID   string `json:"order_id"`
			Status    string `json:"status"`
			Currency  string `json:"currency"`
			Price     int64  `json:"price"`
			Duplicate bool   `json:"duplicate"`
		}
		r, e := c.do(http.MethodPost, "/api/v1/shop/buy", map[string]any{
			"product_id": "gold_item_box",
			"biz_id":     bizID,
		}, &reply)
		if e != nil {
			return nil, e
		}
		return r, nil
	}
	shopBiz1 := fmt.Sprintf("smoke-shop-%d-1", login.PlayerID)
	beforeBuy, err := readBalance()
	if err != nil {
		return err
	}
	var buyReply struct {
		OK        bool   `json:"ok"`
		OrderID   string `json:"order_id"`
		Status    string `json:"status"`
		Currency  string `json:"currency"`
		Price     int64  `json:"price"`
		Duplicate bool   `json:"duplicate"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/shop/buy", map[string]any{
		"product_id": "gold_item_box", "biz_id": shopBiz1,
	}, &buyReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !buyReply.OK || buyReply.Status != "delivered" || buyReply.Price != 100 || buyReply.Currency != "gold" || buyReply.Duplicate {
		return fmt.Errorf("shop buy first: code=%d msg=%s data=%+v", resp.Code, resp.Msg, buyReply)
	}
	afterBuy, err := readBalance()
	if err != nil {
		return err
	}
	if afterBuy.Gold != beforeBuy.Gold-100 {
		return fmt.Errorf("shop buy gold mismatch: before=%d after=%d", beforeBuy.Gold, afterBuy.Gold)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/shop/buy", map[string]any{
		"product_id": "gold_item_box", "biz_id": shopBiz1,
	}, &buyReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !buyReply.OK || !buyReply.Duplicate || buyReply.Status != "delivered" {
		return fmt.Errorf("shop buy duplicate not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, buyReply)
	}
	afterBuyDup, err := readBalance()
	if err != nil {
		return err
	}
	if afterBuyDup.Gold != afterBuy.Gold {
		return fmt.Errorf("duplicate shop buy charged again: before=%d after=%d", afterBuy.Gold, afterBuyDup.Gold)
	}
	orderID := buyReply.OrderID
	for i := 2; i <= 3; i++ {
		resp, err = buyBox(fmt.Sprintf("smoke-shop-%d-%d", login.PlayerID, i))
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return fmt.Errorf("shop buy #%d: code=%d msg=%s", i, resp.Code, resp.Msg)
		}
	}
	resp, err = buyBox(fmt.Sprintf("smoke-shop-%d-4", login.PlayerID))
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("4th daily-limited shop buy was accepted")
	}
	fmt.Printf("25. shop buy + limit ok: order=%s daily limit rejected\n", orderID)

	// 25.1 订单查询：订单归属校验通过且状态为 delivered
	var orderInfo struct {
		OrderID   string `json:"order_id"`
		ProductID string `json:"product_id"`
		Status    string `json:"status"`
		Price     int64  `json:"price"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/shop/orders/"+orderID, nil, &orderInfo)
	if err != nil {
		return err
	}
	if resp.Code != 0 || orderInfo.Status != "delivered" || orderInfo.ProductID != "gold_item_box" || orderInfo.Price != 100 {
		return fmt.Errorf("get shop order: code=%d msg=%s data=%+v", resp.Code, resp.Msg, orderInfo)
	}
	fmt.Printf("25.1 shop order ok: status=%s\n", orderInfo.Status)

	// 26. 钻石购买：扣钻石并发放道具，验证钻石账本链路
	beforeDiamond, err := readBalance()
	if err != nil {
		return err
	}
	resp, err = c.do(http.MethodPost, "/api/v1/shop/buy", map[string]any{
		"product_id": "diamond_item_box",
		"biz_id":     fmt.Sprintf("smoke-shop-diamond-%d", login.PlayerID),
	}, &buyReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !buyReply.OK || buyReply.Status != "delivered" || buyReply.Currency != "diamond" || buyReply.Price != 5 {
		return fmt.Errorf("shop diamond buy: code=%d msg=%s data=%+v", resp.Code, resp.Msg, buyReply)
	}
	afterDiamond, err := readBalance()
	if err != nil {
		return err
	}
	if beforeDiamond.Diamond < 5 || afterDiamond.Diamond != beforeDiamond.Diamond-5 {
		return fmt.Errorf("diamond balance mismatch: before=%+v after=%+v", beforeDiamond, afterDiamond)
	}
	fmt.Printf("26. diamond shop buy ok: diamond %d -> %d\n", beforeDiamond.Diamond, afterDiamond.Diamond)

	// 27. 道具使用：消耗 1 个道具 1 并获得 100 金币；重复 biz_id 不重复消耗/发奖
	var invBefore struct {
		Items []struct {
			ItemID int32 `json:"item_id"`
			Count  int64 `json:"count"`
		} `json:"items"`
	}
	resp, err = c.do(http.MethodGet, "/api/v1/inventory", nil, &invBefore)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("get inventory before use: code=%d msg=%s", resp.Code, resp.Msg)
	}
	item1Count := int64(0)
	for _, it := range invBefore.Items {
		if it.ItemID == 1 {
			item1Count = it.Count
		}
	}
	if item1Count < 1 {
		return fmt.Errorf("no item 1 in inventory before use: %+v", invBefore.Items)
	}
	beforeUse, err := readBalance()
	if err != nil {
		return err
	}
	var useReply struct {
		OK        bool  `json:"ok"`
		Remaining int64 `json:"remaining"`
		Gold      int64 `json:"gold"`
		Duplicate bool  `json:"duplicate"`
	}
	useBiz := fmt.Sprintf("smoke-use-%d", login.PlayerID)
	resp, err = c.do(http.MethodPost, "/api/v1/inventory/use", map[string]any{
		"item_id": 1, "count": 1, "biz_id": useBiz,
	}, &useReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !useReply.OK || useReply.Gold != 100 || useReply.Duplicate || useReply.Remaining != item1Count-1 {
		return fmt.Errorf("use item: code=%d msg=%s data=%+v", resp.Code, resp.Msg, useReply)
	}
	afterUse, err := readBalance()
	if err != nil {
		return err
	}
	if afterUse.Gold != beforeUse.Gold+100 {
		return fmt.Errorf("use item gold mismatch: before=%d after=%d", beforeUse.Gold, afterUse.Gold)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/inventory/use", map[string]any{
		"item_id": 1, "count": 1, "biz_id": useBiz,
	}, &useReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !useReply.OK || !useReply.Duplicate {
		return fmt.Errorf("duplicate use item not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, useReply)
	}
	afterUseDup, err := readBalance()
	if err != nil {
		return err
	}
	if afterUseDup.Gold != afterUse.Gold {
		return fmt.Errorf("duplicate use item granted gold twice: before=%d after=%d", afterUse.Gold, afterUseDup.Gold)
	}
	fmt.Printf("27. use item ok: remaining=%d gold %d -> %d\n", useReply.Remaining, beforeUse.Gold, afterUse.Gold)

	// 28. 塔升级金币不足：用全新游客验证余额不足时返回业务拒绝且不升级
	poorClient := &client{base: c.base, hc: c.hc, admin: c.admin}
	// 通过独立设备号创建 0 金币新玩家
	var poorLogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = poorClient.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{
		"device_id": fmt.Sprintf("smoke-poor-%d", time.Now().UnixNano()),
	}, &poorLogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || poorLogin.Token == "" {
		return fmt.Errorf("poor guest login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	poorClient.token = poorLogin.Token
	// 新玩家尚未通关任何关卡：仅第 1 关解锁
	poorCatalog, err := fetchStages(poorClient)
	if err != nil {
		return err
	}
	p1, p2, p3 := findStage(poorCatalog, 1), findStage(poorCatalog, 2), findStage(poorCatalog, 3)
	if p1 == nil || p2 == nil || p3 == nil || !p1.Unlocked || p2.Unlocked || p3.Unlocked {
		return fmt.Errorf("new player stage unlock unexpected: p1=%+v p2=%+v p3=%+v", p1, p2, p3)
	}
	fmt.Printf("27.1 new player stage catalog ok: stage 1 unlocked, stage 2/3 locked\n")

	resp, err = poorClient.do(http.MethodPost, "/api/v1/towers/1/upgrade", map[string]any{
		"biz_id": "smoke-poor-unlock",
	}, &towerUp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !towerUp.OK || towerUp.Level != 1 {
		return fmt.Errorf("poor unlock tower: code=%d msg=%s data=%+v", resp.Code, resp.Msg, towerUp)
	}
	resp, err = poorClient.do(http.MethodPost, "/api/v1/towers/1/upgrade", map[string]any{
		"biz_id": "smoke-poor-upgrade",
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("tower upgrade with zero gold was accepted")
	}
	fmt.Printf("28. tower insufficient balance rejected as expected: code=%d msg=%s\n", resp.Code, resp.Msg)

	// 29. 阶段二新机制关卡（关卡 4）：多攻击模式/元素伤害/飞行/分裂/Boss/技能/波次奖励与提前召唤
	// 本地引擎模拟通关后诚实上报，服务端按开局 engine_version=2 重放校验应通过
	start4, err := startBattleStage(c, 4)
	if err != nil {
		return err
	}
	var cfg4 engine.Config
	if err := json.Unmarshal([]byte(start4.ConfigJSON), &cfg4); err != nil {
		return fmt.Errorf("parse phase2 stage config: %w", err)
	}
	if start4.EngineVersion != engine.EngineVersionMechanics || cfg4.EngineVersion != engine.EngineVersionMechanics {
		return fmt.Errorf("phase2 stage engine_version mismatch: reply=%d config=%d",
			start4.EngineVersion, cfg4.EngineVersion)
	}
	if cfg4.Mode != engine.ModeChallenge || len(cfg4.Skills) == 0 {
		return fmt.Errorf("phase2 stage missing mechanics: mode=%s skills=%d", cfg4.Mode, len(cfg4.Skills))
	}
	actions4 := phase2Actions()
	result4 := engine.Run(start4.Seed, cfg4, actions4)
	if !result4.Won || result4.Leaked != 0 || result4.Killed != 10 {
		return fmt.Errorf("phase2 stage local simulation unexpected: %+v", result4)
	}
	time.Sleep(1100 * time.Millisecond)
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      start4.BattleID,
		"actions":        actions4,
		"claimed_result": result4,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("phase2 settle honest: code=%d msg=%s", resp.Code, resp.Msg)
	}
	fmt.Printf("29. phase2 mechanics stage ok: battle_id=%s stars=%d killed=%d ticks=%d gold=%d\n",
		start4.BattleID, result4.Stars, result4.Killed, result4.Ticks, result4.Gold)

	// 30. 新机制关卡篡改结算结果（修改 tick/金币）应被重放校验拒绝
	start5, err := startBattleStage(c, 4)
	if err != nil {
		return err
	}
	var cfg5 engine.Config
	if err := json.Unmarshal([]byte(start5.ConfigJSON), &cfg5); err != nil {
		return fmt.Errorf("parse phase2 stage config: %w", err)
	}
	result5 := engine.Run(start5.Seed, cfg5, actions4)
	tampered5 := result5
	tampered5.Ticks += 777
	tampered5.Gold += 500
	time.Sleep(1100 * time.Millisecond)
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      start5.BattleID,
		"actions":        actions4,
		"claimed_result": tampered5,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("phase2 tampered result was accepted")
	}
	fmt.Printf("30. phase2 tampered settle rejected as expected: code=%d msg=%s\n", resp.Code, resp.Msg)

	// 31. 留存：使用全新账号，避免既有进度影响签到/任务/成就/引导断言
	rc := &client{base: c.base, hc: c.hc}
	var rLogin struct {
		PlayerID int64  `json:"player_id"`
		Token    string `json:"token"`
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{
		"device_id": fmt.Sprintf("smoke-retention-%d", time.Now().UnixNano()),
	}, &rLogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || rLogin.Token == "" {
		return fmt.Errorf("retention guest login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	rc.token = rLogin.Token

	// 32. 签到：首次领取、重复签到幂等且不重复入账
	var signinStatus struct {
		Enabled     bool   `json:"enabled"`
		Today       string `json:"today"`
		SignedToday bool   `json:"signed_today"`
		Streak      int32  `json:"streak"`
		DayIndex    int32  `json:"day_index"`
		CycleDays   int32  `json:"cycle_days"`
		Timezone    string `json:"timezone"`
	}
	resp, err = rc.do(http.MethodGet, "/api/v1/signin", nil, &signinStatus)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !signinStatus.Enabled || signinStatus.SignedToday || signinStatus.DayIndex != 1 || signinStatus.CycleDays != 7 {
		return fmt.Errorf("initial signin status unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, signinStatus)
	}
	goldBefore, err := walletGold(rc)
	if err != nil {
		return err
	}
	var signinResp struct {
		Ok        bool   `json:"ok"`
		Date      string `json:"date"`
		Streak    int32  `json:"streak"`
		DayIndex  int32  `json:"day_index"`
		Duplicate bool   `json:"duplicate"`
		Gold      int64  `json:"gold"`
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/signin", map[string]any{}, &signinResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !signinResp.Ok || signinResp.Duplicate || signinResp.Streak != 1 || signinResp.DayIndex != 1 || signinResp.Gold != 100 {
		return fmt.Errorf("first signin unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, signinResp)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/signin", map[string]any{}, &signinResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !signinResp.Ok || !signinResp.Duplicate {
		return fmt.Errorf("duplicate signin not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, signinResp)
	}
	goldAfter, err := walletGold(rc)
	if err != nil {
		return err
	}
	if goldAfter != goldBefore+100 {
		return fmt.Errorf("signin credit mismatch: before=%d after=%d", goldBefore, goldAfter)
	}
	fmt.Printf("31. retention signin ok: date=%s streak=%d day_index=%d gold %d -> %d (duplicate idempotent)\n",
		signinResp.Date, signinResp.Streak, signinResp.DayIndex, goldBefore, goldAfter)

	// 33. 任务与成就：完成一局关卡触发 battle.settled 事件，等待异步进度落库后领奖并验证幂等
	startRet, err := startBattleStage(rc, 1)
	if err != nil {
		return err
	}
	var cfgRet engine.Config
	if err := json.Unmarshal([]byte(startRet.ConfigJSON), &cfgRet); err != nil {
		return fmt.Errorf("parse retention stage config: %w", err)
	}
	actionsRet := sampleActions()
	resultRet := engine.Run(startRet.Seed, cfgRet, actionsRet)
	time.Sleep(1100 * time.Millisecond)
	resp, err = rc.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      startRet.BattleID,
		"actions":        actionsRet,
		"claimed_result": resultRet,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("retention settle: code=%d msg=%s", resp.Code, resp.Msg)
	}

	type questItem struct {
		QuestID   int32 `json:"quest_id"`
		Progress  int32 `json:"progress"`
		Claimed   bool  `json:"claimed"`
		Claimable bool  `json:"claimable"`
	}
	questsReady := func() (bool, error) {
		var ql struct {
			Quests []questItem `json:"quests"`
		}
		r, err := rc.do(http.MethodGet, "/api/v1/quests", nil, &ql)
		if err != nil {
			return false, err
		}
		if r.Code != 0 {
			return false, fmt.Errorf("list quests: code=%d msg=%s", r.Code, r.Msg)
		}
		ready := map[int32]bool{}
		for _, q := range ql.Quests {
			ready[q.QuestID] = q.Claimable
		}
		return ready[101] && ready[102], nil
	}
	if err := waitUntil(8*time.Second, questsReady); err != nil {
		return fmt.Errorf("quests not claimable after settle: %w", err)
	}

	type claimResp struct {
		Ok        bool  `json:"ok"`
		Gold      int64 `json:"gold"`
		Diamond   int64 `json:"diamond"`
		Duplicate bool  `json:"duplicate"`
	}
	goldRet, err := walletGold(rc)
	if err != nil {
		return err
	}
	var qClaim claimResp
	resp, err = rc.do(http.MethodPost, "/api/v1/quests/101/claim", map[string]any{}, &qClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !qClaim.Ok || qClaim.Duplicate || qClaim.Gold != 100 {
		return fmt.Errorf("claim daily login quest: code=%d msg=%s data=%+v", resp.Code, resp.Msg, qClaim)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/quests/101/claim", map[string]any{}, &qClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !qClaim.Ok || !qClaim.Duplicate {
		return fmt.Errorf("duplicate quest claim not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, qClaim)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/quests/102/claim", map[string]any{}, &qClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !qClaim.Ok || qClaim.Duplicate || qClaim.Gold != 150 {
		return fmt.Errorf("claim battle clear quest: code=%d msg=%s data=%+v", resp.Code, resp.Msg, qClaim)
	}
	goldRet2, err := walletGold(rc)
	if err != nil {
		return err
	}
	if goldRet2 != goldRet+250 {
		return fmt.Errorf("quest claim credit mismatch: before=%d after=%d", goldRet, goldRet2)
	}
	fmt.Printf("32. retention quests ok: login/battle_clear claimed, duplicate idempotent, gold %d -> %d\n", goldRet, goldRet2)

	// 成就 1001（累计通关 1 次）由同一 battle.settled 事件累计，等待进度落库后领取。
	achvReady := func() (bool, error) {
		var al struct {
			Achievements []struct {
				AchievementID int32 `json:"achievement_id"`
				Claimable     bool  `json:"claimable"`
			} `json:"achievements"`
		}
		r, err := rc.do(http.MethodGet, "/api/v1/achievements", nil, &al)
		if err != nil {
			return false, err
		}
		if r.Code != 0 {
			return false, fmt.Errorf("list achievements: code=%d msg=%s", r.Code, r.Msg)
		}
		for _, a := range al.Achievements {
			if a.AchievementID == 1001 {
				return a.Claimable, nil
			}
		}
		return false, nil
	}
	if err := waitUntil(8*time.Second, achvReady); err != nil {
		return fmt.Errorf("achievement 1001 not claimable: %w", err)
	}
	var aClaim claimResp
	resp, err = rc.do(http.MethodPost, "/api/v1/achievements/1001/claim", map[string]any{}, &aClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !aClaim.Ok || aClaim.Duplicate || aClaim.Gold != 200 {
		return fmt.Errorf("claim achievement: code=%d msg=%s data=%+v", resp.Code, resp.Msg, aClaim)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/achievements/1001/claim", map[string]any{}, &aClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !aClaim.Ok || !aClaim.Duplicate {
		return fmt.Errorf("duplicate achievement claim not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, aClaim)
	}
	goldRet3, err := walletGold(rc)
	if err != nil {
		return err
	}
	if goldRet3 != goldRet2+200 {
		return fmt.Errorf("achievement credit mismatch: before=%d after=%d", goldRet2, goldRet3)
	}
	fmt.Printf("33. retention achievement ok: 1001 claimed (+200), gold %d -> %d\n", goldRet2, goldRet3)

	// 34. 新手引导：顺序推进、跳步拒绝、奖励幂等
	var guideResp struct {
		CurrentStep int32 `json:"current_step"`
		Completed   bool  `json:"completed"`
		Steps       []any `json:"steps"`
	}
	resp, err = rc.do(http.MethodGet, "/api/v1/player/guide", nil, &guideResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || guideResp.CurrentStep != 0 || guideResp.Completed || len(guideResp.Steps) != 3 {
		return fmt.Errorf("initial guide unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, guideResp)
	}
	advanceResp := struct {
		Ok        bool  `json:"ok"`
		Step      int32 `json:"step"`
		Duplicate bool  `json:"duplicate"`
		Gold      int64 `json:"gold"`
	}{}
	resp, err = rc.do(http.MethodPost, "/api/v1/player/guide", map[string]any{}, &advanceResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !advanceResp.Ok || advanceResp.Step != 1 || advanceResp.Duplicate {
		return fmt.Errorf("advance guide step 1: code=%d msg=%s data=%+v", resp.Code, resp.Msg, advanceResp)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/player/guide", map[string]any{"step": 3}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("skip guide step was accepted")
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/player/guide", map[string]any{"step": 2}, &advanceResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !advanceResp.Ok || advanceResp.Step != 2 || advanceResp.Duplicate || advanceResp.Gold != 50 {
		return fmt.Errorf("advance guide step 2: code=%d msg=%s data=%+v", resp.Code, resp.Msg, advanceResp)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/player/guide", map[string]any{"step": 2}, &advanceResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !advanceResp.Ok || !advanceResp.Duplicate {
		return fmt.Errorf("duplicate guide advance not idempotent: code=%d msg=%s data=%+v", resp.Code, resp.Msg, advanceResp)
	}
	resp, err = rc.do(http.MethodPost, "/api/v1/player/guide", map[string]any{}, &advanceResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !advanceResp.Ok || advanceResp.Step != 3 || advanceResp.Gold != 100 {
		return fmt.Errorf("advance guide step 3: code=%d msg=%s data=%+v", resp.Code, resp.Msg, advanceResp)
	}
	resp, err = rc.do(http.MethodGet, "/api/v1/player/guide", nil, &guideResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || guideResp.CurrentStep != 3 || !guideResp.Completed {
		return fmt.Errorf("final guide state unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, guideResp)
	}
	goldRet4, err := walletGold(rc)
	if err != nil {
		return err
	}
	if goldRet4 != goldRet3+150 {
		return fmt.Errorf("guide reward credit mismatch: before=%d after=%d", goldRet3, goldRet4)
	}
	fmt.Printf("34. retention guide ok: steps 1->2->3 completed, skip rejected, duplicate idempotent, gold %d -> %d\n", goldRet3, goldRet4)

	// 35. 全服邮件与公告：管理端创建 → 玩家列表合并展示 → 已读/幂等领取 → 奖励入账；Region 过滤与公告渠道过滤
	var createdMail struct {
		ID int64 `json:"id"`
	}
	nowUnix := time.Now().Unix()
	resp, err = c.do(http.MethodPost, "/api/v1/admin/global-mails", map[string]any{
		"title":         fmt.Sprintf("全服补偿-%d", time.Now().UnixNano()),
		"content":       "全服补偿邮件",
		"reward_json":   `{"gold":123,"diamond":7,"exp":20,"items":[{"item_id":1,"count":2}]}`,
		"target_region": "local",
		"expire_at":     nowUnix + 3600,
	}, &createdMail)
	if err != nil {
		return err
	}
	if resp.Code != 0 || createdMail.ID <= 0 {
		return fmt.Errorf("admin create global mail: code=%d msg=%s data=%+v", resp.Code, resp.Msg, createdMail)
	}
	var otherRegionMail struct {
		ID int64 `json:"id"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/admin/global-mails", map[string]any{
		"title":         "其他区服邮件",
		"content":       "不应出现在 local",
		"reward_json":   `{"gold":1}`,
		"target_region": "other-region",
	}, &otherRegionMail)
	if err != nil {
		return err
	}
	if resp.Code != 0 || otherRegionMail.ID <= 0 {
		return fmt.Errorf("admin create other-region global mail: code=%d msg=%s", resp.Code, resp.Msg)
	}

	var annAll, annIOS struct {
		ID int64 `json:"id"`
	}
	resp, err = c.do(http.MethodPost, "/api/v1/admin/announcements", map[string]any{
		"title":      "全渠道公告",
		"content":    "停服维护通知",
		"pinned":     true,
		"channel":    "all",
		"sort_order": 1,
	}, &annAll)
	if err != nil {
		return err
	}
	if resp.Code != 0 || annAll.ID <= 0 {
		return fmt.Errorf("admin create all-channel announcement: code=%d msg=%s", resp.Code, resp.Msg)
	}
	resp, err = c.do(http.MethodPost, "/api/v1/admin/announcements", map[string]any{
		"title":      "iOS 公告",
		"content":    "iOS 活动",
		"channel":    "ios",
		"sort_order": 2,
	}, &annIOS)
	if err != nil {
		return err
	}
	if resp.Code != 0 || annIOS.ID <= 0 {
		return fmt.Errorf("admin create ios announcement: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var androidAnn, iosAnn announcementList
	resp, err = rc.do(http.MethodGet, "/api/v1/announcements?channel=android", nil, &androidAnn)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !hasAnnouncement(androidAnn, annAll.ID) || hasAnnouncement(androidAnn, annIOS.ID) {
		return fmt.Errorf("android announcements unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, androidAnn)
	}
	for _, a := range androidAnn.Announcements {
		if a.ID == annAll.ID && !a.Pinned {
			return fmt.Errorf("all-channel announcement should be pinned: %+v", a)
		}
	}
	resp, err = rc.do(http.MethodGet, "/api/v1/announcements?channel=ios", nil, &iosAnn)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !hasAnnouncement(iosAnn, annAll.ID) || !hasAnnouncement(iosAnn, annIOS.ID) {
		return fmt.Errorf("ios announcements unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, iosAnn)
	}

	type mailListResp struct {
		Mails []struct {
			ID        int64  `json:"id"`
			Title     string `json:"title"`
			Gold      int64  `json:"gold"`
			Diamond   int64  `json:"diamond"`
			Exp       int64  `json:"exp"`
			Read      bool   `json:"read"`
			Claimed   bool   `json:"claimed"`
			IsGlobal  bool   `json:"is_global"`
			CreatedAt int64  `json:"created_at"`
			Items     []struct {
				ItemID int32 `json:"item_id"`
				Count  int64 `json:"count"`
			} `json:"items"`
		} `json:"mails"`
	}
	findMail := func(list *mailListResp, id int64) (int, bool) {
		for i := range list.Mails {
			if list.Mails[i].ID == id {
				return i, true
			}
		}
		return -1, false
	}
	var mailList mailListResp
	resp, err = rc.do(http.MethodGet, "/api/v1/mails", nil, &mailList)
	if err != nil {
		return err
	}
	idx, ok := findMail(&mailList, createdMail.ID)
	if resp.Code != 0 || !ok {
		return fmt.Errorf("global mail not in list: code=%d msg=%s id=%d list=%+v", resp.Code, resp.Msg, createdMail.ID, mailList)
	}
	gm := mailList.Mails[idx]
	if !gm.IsGlobal || gm.Read || gm.Claimed || gm.Gold != 123 || gm.Diamond != 7 || gm.Exp != 20 ||
		len(gm.Items) != 1 || gm.Items[0].ItemID != 1 || gm.Items[0].Count != 2 {
		return fmt.Errorf("global mail fields unexpected: %+v", gm)
	}
	if _, leaked := findMail(&mailList, otherRegionMail.ID); leaked {
		return fmt.Errorf("other-region global mail leaked into local player list")
	}

	resp, err = rc.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/read", createdMail.ID), map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("read global mail: code=%d msg=%s", resp.Code, resp.Msg)
	}
	goldBeforeGlobal, err := walletGold(rc)
	if err != nil {
		return err
	}
	var globalClaim struct {
		Ok      bool  `json:"ok"`
		Gold    int64 `json:"gold"`
		Diamond int64 `json:"diamond"`
		Exp     int64 `json:"exp"`
		Items   []struct {
			ItemID int32 `json:"item_id"`
			Count  int64 `json:"count"`
		} `json:"items"`
	}
	resp, err = rc.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/claim", createdMail.ID), map[string]any{}, &globalClaim)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !globalClaim.Ok || globalClaim.Gold != 123 || globalClaim.Diamond != 7 || globalClaim.Exp != 20 ||
		len(globalClaim.Items) != 1 || globalClaim.Items[0].ItemID != 1 || globalClaim.Items[0].Count != 2 {
		return fmt.Errorf("claim global mail unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, globalClaim)
	}
	goldAfterGlobal, err := walletGold(rc)
	if err != nil {
		return err
	}
	if goldAfterGlobal != goldBeforeGlobal+123 {
		return fmt.Errorf("global mail gold credit mismatch: before=%d after=%d", goldBeforeGlobal, goldAfterGlobal)
	}
	// 重复领取必须被拒绝且不重复入账。
	resp, err = rc.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/claim", createdMail.ID), map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("duplicate global mail claim was accepted")
	}
	if err := waitUntil(8*time.Second, func() (bool, error) {
		var inv struct {
			Items []struct {
				ItemID int32 `json:"item_id"`
				Count  int64 `json:"count"`
			} `json:"items"`
		}
		r, err := rc.do(http.MethodGet, "/api/v1/inventory", nil, &inv)
		if err != nil {
			return false, err
		}
		if r.Code != 0 {
			return false, fmt.Errorf("get inventory: code=%d msg=%s", r.Code, r.Msg)
		}
		for _, it := range inv.Items {
			if it.ItemID == 1 && it.Count >= 2 {
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("global mail item not credited into inventory: %w", err)
	}
	resp, err = rc.do(http.MethodGet, "/api/v1/mails", nil, &mailList)
	if err != nil {
		return err
	}
	idx, ok = findMail(&mailList, createdMail.ID)
	if resp.Code != 0 || !ok || !mailList.Mails[idx].Read || !mailList.Mails[idx].Claimed {
		return fmt.Errorf("global mail should be read+claimed after claim: code=%d list=%+v", resp.Code, mails)
	}
	fmt.Printf("35. phase2 ops mail/announcement ok: global mail claimed +123 gold, duplicate rejected, announcements filtered by channel\n")

	// 36. 账号基础：游客绑定正式账号 → 登出递增会话版本使旧 token 立即失效 → 新密码登录可用
	ac := &client{base: c.base, hc: c.hc}
	var acLogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = ac.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{
		"device_id": fmt.Sprintf("smoke-account-%d", time.Now().UnixNano()),
	}, &acLogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || acLogin.Token == "" || acLogin.PlayerID <= 0 {
		return fmt.Errorf("account guest login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	ac.token = acLogin.Token
	username := fmt.Sprintf("smoke_user_%d", time.Now().UnixNano()%100000000)
	resp, err = ac.do(http.MethodPost, "/api/v1/auth/bind", map[string]string{
		"username": username,
		"password": "smoke-pass-1",
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("bind account: code=%d msg=%s", resp.Code, resp.Msg)
	}
	// 重复绑定返回冲突。
	resp, err = ac.do(http.MethodPost, "/api/v1/auth/bind", map[string]string{
		"username": username + "_x",
		"password": "smoke-pass-1",
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("duplicate bind was accepted")
	}
	var oldToken = ac.token
	var logoutResp struct {
		Ok             bool  `json:"ok"`
		SessionVersion int64 `json:"session_version"`
	}
	resp, err = ac.do(http.MethodPost, "/api/v1/auth/logout", map[string]any{}, &logoutResp)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !logoutResp.Ok || logoutResp.SessionVersion < 2 {
		return fmt.Errorf("logout unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, logoutResp)
	}
	// 当前请求所持旧 token 立即失效（网关会话版本校验返回 401 业务码）。
	resp, err = ac.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("old token still accepted after logout")
	}
	// 使用绑定后的账号密码登录，player_id 保持不变，新 token 可用。
	var relogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = ac.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": username,
		"password": "smoke-pass-1",
	}, &relogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || relogin.Token == "" || relogin.PlayerID != acLogin.PlayerID {
		return fmt.Errorf("login bound account unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, relogin)
	}
	ac.token = relogin.Token
	resp, err = ac.do(http.MethodGet, "/api/v1/player/profile", nil, &struct {
		PlayerID int64 `json:"player_id"`
	}{})
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("new token rejected after relogin: code=%d msg=%s", resp.Code, resp.Msg)
	}
	oldClient := &client{base: c.base, hc: c.hc, token: oldToken}
	resp, err = oldClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("old token accepted again after relogin")
	}
	fmt.Printf("36. phase2 ops account ok: bind=%s logout sv=%d old token rejected, relogin works\n", username, logoutResp.SessionVersion)

	// 37. 昵称与头像：字符/敏感词校验、修改生效、冷却期内换昵称拒绝、仅改头像允许
	pc := &client{base: c.base, hc: c.hc}
	var pcLogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = pc.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{
		"device_id": fmt.Sprintf("smoke-profile-%d", time.Now().UnixNano()),
	}, &pcLogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || pcLogin.Token == "" {
		return fmt.Errorf("profile guest login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	pc.token = pcLogin.Token
	resp, err = pc.do(http.MethodPatch, "/api/v1/player/profile", map[string]any{"nickname": "x"}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("too-short nickname was accepted")
	}
	resp, err = pc.do(http.MethodPatch, "/api/v1/player/profile", map[string]any{"nickname": "管理员"}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("sensitive nickname was accepted")
	}
	type profileResp struct {
		PlayerID int64  `json:"player_id"`
		Nickname string `json:"nickname"`
		Avatar   string `json:"avatar"`
	}
	var prof profileResp
	resp, err = pc.do(http.MethodPatch, "/api/v1/player/profile", map[string]any{
		"nickname": "勇者小明",
		"avatar":   "https://cdn.example.com/avatar.png",
	}, &prof)
	if err != nil {
		return err
	}
	if resp.Code != 0 || prof.Nickname != "勇者小明" || prof.Avatar != "https://cdn.example.com/avatar.png" {
		return fmt.Errorf("update profile unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, prof)
	}
	resp, err = pc.do(http.MethodPatch, "/api/v1/player/profile", map[string]any{"nickname": "另一个昵称"}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("nickname change during cooldown was accepted")
	}
	resp, err = pc.do(http.MethodPatch, "/api/v1/player/profile", map[string]any{
		"avatar": "https://cdn.example.com/avatar2.png",
	}, &prof)
	if err != nil {
		return err
	}
	if resp.Code != 0 || prof.Nickname != "勇者小明" || prof.Avatar != "https://cdn.example.com/avatar2.png" {
		return fmt.Errorf("avatar-only update unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, prof)
	}
	var gotProfile profileResp
	resp, err = pc.do(http.MethodGet, "/api/v1/player/profile", nil, &gotProfile)
	if err != nil {
		return err
	}
	if resp.Code != 0 || gotProfile.Nickname != "勇者小明" || gotProfile.Avatar != "https://cdn.example.com/avatar2.png" {
		return fmt.Errorf("profile after update unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, gotProfile)
	}
	fmt.Printf("37. phase2 ops profile ok: nickname=%s avatar updated, cooldown enforced\n", gotProfile.Nickname)

	// 38. 排行榜赛季：管理端创建短赛季 → 挑战模式通关写入多维榜与自身排名 →
	// 到期自动结算发奖/快照落库 → 重复结算幂等与历史快照分页。
	type seasonEntry struct {
		PlayerID int64 `json:"player_id"`
		Score    int32 `json:"score"`
		Rank     int32 `json:"rank"`
	}
	type seasonRankData struct {
		Season struct {
			SeasonID  int64  `json:"season_id"`
			Status    string `json:"status"`
			SettledAt int64  `json:"settled_at"`
		} `json:"season"`
		Entries      []seasonEntry `json:"entries"`
		SelfPlayerID int64         `json:"self_player_id"`
		SelfRank     int32         `json:"self_rank"`
		SelfScore    int32         `json:"self_score"`
	}
	var createdSeason struct {
		Season struct {
			SeasonID int64  `json:"season_id"`
			Status   string `json:"status"`
		} `json:"season"`
	}
	// 短赛季窗口留出约 15 秒完成“创建 → 战斗结算 → 事件异步写榜”，
	// 到期后由后台结算任务（本地扫描周期 1s）自动发奖与落快照。
	seasonStart := time.Now().Unix() - 2
	seasonEnd := time.Now().Unix() + 15
	resp, err = c.do(http.MethodPost, "/api/v1/admin/rank/seasons", map[string]any{
		"name":              fmt.Sprintf("smoke-season-%d", time.Now().UnixNano()),
		"start_at":          seasonStart,
		"end_at":            seasonEnd,
		"modes":             []string{"normal", "challenge"},
		"reward_rules_json": `[{"rank_from":1,"rank_to":1,"reward":{"gold":77,"diamond":3,"exp":9,"items":[{"item_id":1,"count":1}]}}]`,
		"top_n":             10,
	}, &createdSeason)
	if err != nil {
		return err
	}
	if resp.Code != 0 || createdSeason.Season.SeasonID <= 0 || createdSeason.Season.Status != "active" {
		return fmt.Errorf("admin create rank season: code=%d msg=%s data=%+v", resp.Code, resp.Msg, createdSeason)
	}
	seasonID := createdSeason.Season.SeasonID
	// 奖励名次区间重叠的配置必须被拒绝。
	resp, err = c.do(http.MethodPost, "/api/v1/admin/rank/seasons", map[string]any{
		"name":              "smoke-bad-season",
		"start_at":          seasonStart,
		"end_at":            seasonEnd,
		"reward_rules_json": `[{"rank_from":1,"rank_to":3,"reward":{"gold":1}},{"rank_from":3,"rank_to":5,"reward":{"gold":2}}]`,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("overlapping reward rules season was accepted")
	}

	// 挑战模式关卡 4 通关，为赛季写入总星级榜、关卡 4 榜与 challenge 模式榜。
	startSeason, err := startBattleStage(c, 4)
	if err != nil {
		return err
	}
	var cfgSeason engine.Config
	if err := json.Unmarshal([]byte(startSeason.ConfigJSON), &cfgSeason); err != nil {
		return fmt.Errorf("parse season stage config: %w", err)
	}
	if cfgSeason.Mode != engine.ModeChallenge {
		return fmt.Errorf("season stage mode=%s want challenge", cfgSeason.Mode)
	}
	actionsSeason := phase2Actions()
	resultSeason := engine.Run(startSeason.Seed, cfgSeason, actionsSeason)
	time.Sleep(1100 * time.Millisecond)
	resp, err = c.do(http.MethodPost, "/api/v1/battle/settle", map[string]any{
		"battle_id":      startSeason.BattleID,
		"actions":        actionsSeason,
		"claimed_result": resultSeason,
	}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("settle season battle: code=%d msg=%s", resp.Code, resp.Msg)
	}

	fetchSeasonRank := func(board string, stageID int32, mode string) (*seasonRankData, error) {
		path := fmt.Sprintf("/api/v1/rank/seasons/%d?board=%s&limit=10", seasonID, board)
		if stageID > 0 {
			path += fmt.Sprintf("&stage_id=%d", stageID)
		}
		if mode != "" {
			path += "&mode=" + mode
		}
		var data seasonRankData
		r, err := c.do(http.MethodGet, path, nil, &data)
		if err != nil {
			return nil, err
		}
		if r.Code != 0 {
			return nil, fmt.Errorf("get season rank board=%s: code=%d msg=%s", board, r.Code, r.Msg)
		}
		return &data, nil
	}
	findEntry := func(entries []seasonEntry, pid int64) (seasonEntry, bool) {
		for _, e := range entries {
			if e.PlayerID == pid {
				return e, true
			}
		}
		return seasonEntry{}, false
	}

	// 等待 battle.settled 异步消费者写入赛季总星级榜并校验自身排名。
	err = waitUntil(10*time.Second, func() (bool, error) {
		tr, err := fetchSeasonRank("total_stars", 0, "")
		if err != nil {
			return false, err
		}
		e, ok := findEntry(tr.Entries, login.PlayerID)
		if !ok {
			return false, nil
		}
		if e.Rank != 1 || e.Score <= 0 || tr.SelfPlayerID != login.PlayerID || tr.SelfRank != 1 || tr.SelfScore != e.Score {
			return false, fmt.Errorf("season total board self unexpected: entry=%+v self=(%d,%d) data=%+v",
				e, tr.SelfRank, tr.SelfScore, tr)
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("season total board not updated: %w", err)
	}
	stageBoard, err := fetchSeasonRank("stage", 4, "")
	if err != nil {
		return err
	}
	if _, ok := findEntry(stageBoard.Entries, login.PlayerID); !ok || stageBoard.SelfRank != 1 {
		return fmt.Errorf("season stage board missing player: data=%+v", stageBoard)
	}
	modeBoard, err := fetchSeasonRank("mode", 0, "challenge")
	if err != nil {
		return err
	}
	if _, ok := findEntry(modeBoard.Entries, login.PlayerID); !ok || modeBoard.SelfRank != 1 {
		return fmt.Errorf("season challenge mode board missing player: data=%+v", modeBoard)
	}
	// 旧排行接口附 season 参数也能查到赛季榜并带出自身排名。
	var legacySeasonRank struct {
		SeasonID  int64         `json:"season_id"`
		Entries   []seasonEntry `json:"entries"`
		SelfRank  int32         `json:"self_rank"`
		SelfScore int32         `json:"self_score"`
	}
	resp, err = c.do(http.MethodGet, fmt.Sprintf("/api/v1/rank/4?season=%d", seasonID), nil, &legacySeasonRank)
	if err != nil {
		return err
	}
	if resp.Code != 0 || legacySeasonRank.SeasonID != seasonID || legacySeasonRank.SelfRank != 1 {
		return fmt.Errorf("legacy rank with season unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, legacySeasonRank)
	}
	if _, ok := findEntry(legacySeasonRank.Entries, login.PlayerID); !ok {
		return fmt.Errorf("legacy rank with season missing player: %+v", legacySeasonRank)
	}

	// 记录结算前道具 1 数量，作为赛季第 1 名奖励（道具 1 x1）到账基线。
	itemBeforeSettle, err := inventoryItemCount(c, 1)
	if err != nil {
		return err
	}
	goldBeforeSeason, err := walletGold(c)
	if err != nil {
		return err
	}
	// 等待赛季到期并由后台任务（周期 1s）自动完成结算与快照落库。
	err = waitUntil(30*time.Second, func() (bool, error) {
		sr, err := fetchSeasonRank("total_stars", 0, "")
		if err != nil {
			return false, err
		}
		return sr.Season.Status == "settled" && sr.Season.SettledAt > 0, nil
	})
	if err != nil {
		return fmt.Errorf("season not settled automatically: %w", err)
	}
	err = waitUntil(8*time.Second, func() (bool, error) {
		cnt, err := inventoryItemCount(c, 1)
		if err != nil {
			return false, err
		}
		return cnt >= itemBeforeSettle+1, nil
	})
	if err != nil {
		return fmt.Errorf("season reward item not credited: %w", err)
	}
	goldSettled, err := walletGold(c)
	if err != nil {
		return err
	}
	if goldSettled <= goldBeforeSeason {
		return fmt.Errorf("season gold reward not credited: before=%d after=%d", goldBeforeSeason, goldSettled)
	}
	// 道具奖励到账后立即记录，重复结算不得再次发放。
	itemSettled, err := inventoryItemCount(c, 1)
	if err != nil {
		return err
	}
	var repeatSettle struct {
		OK           bool   `json:"ok"`
		Rewarded     int32  `json:"rewarded"`
		SnapshotRows int32  `json:"snapshot_rows"`
		Reason       string `json:"reason"`
	}
	resp, err = c.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/rank/seasons/%d/settle", seasonID), map[string]any{}, &repeatSettle)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !repeatSettle.OK || repeatSettle.Reason != "already settled" || repeatSettle.Rewarded != 0 {
		return fmt.Errorf("repeat settle unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, repeatSettle)
	}
	itemAfterRepeat, err := inventoryItemCount(c, 1)
	if err != nil {
		return err
	}
	if itemAfterRepeat != itemSettled {
		return fmt.Errorf("repeat settle duplicated reward item: before=%d after=%d", itemSettled, itemAfterRepeat)
	}

	// 历史榜快照分页：本短赛季仅当前玩家写入，总榜第 1 页 1 条、第 2 页为空。
	var snapPage struct {
		Entries []struct {
			Rank     int32 `json:"rank"`
			PlayerID int64 `json:"player_id"`
			Score    int32 `json:"score"`
		} `json:"entries"`
		Total    int64 `json:"total"`
		Page     int32 `json:"page"`
		PageSize int32 `json:"page_size"`
	}
	resp, err = c.do(http.MethodGet, fmt.Sprintf("/api/v1/rank/seasons/%d/snapshots?board=total_stars&page=1&page_size=1", seasonID), nil, &snapPage)
	if err != nil {
		return err
	}
	if resp.Code != 0 || snapPage.Total != 1 || len(snapPage.Entries) != 1 ||
		snapPage.Entries[0].Rank != 1 || snapPage.Entries[0].PlayerID != login.PlayerID || snapPage.Entries[0].Score <= 0 {
		return fmt.Errorf("season snapshot page1 unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, snapPage)
	}
	resp, err = c.do(http.MethodGet, fmt.Sprintf("/api/v1/rank/seasons/%d/snapshots?board=total_stars&page=2&page_size=1", seasonID), nil, &snapPage)
	if err != nil {
		return err
	}
	if resp.Code != 0 || snapPage.Total != 1 || len(snapPage.Entries) != 0 || snapPage.Page != 2 {
		return fmt.Errorf("season snapshot page2 unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, snapPage)
	}
	resp, err = c.do(http.MethodGet, fmt.Sprintf("/api/v1/rank/seasons/%d/snapshots?board=mode&mode=challenge&page=1&page_size=10", seasonID), nil, &snapPage)
	if err != nil {
		return err
	}
	if resp.Code != 0 || snapPage.Total != 1 || len(snapPage.Entries) != 1 || snapPage.Entries[0].PlayerID != login.PlayerID {
		return fmt.Errorf("season challenge snapshot unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, snapPage)
	}
	fmt.Printf("38. phase2 rank season ok: season=%d boards(3) self_rank=1 auto-settled, reward item +1 idempotent, snapshots paginated\n", seasonID)

	// 39-42. 阶段三批次 A：GM 后台玩家总览、幂等发奖/发邮件、账号控制与审计落库。
	// 使用独立游客账号演练封禁/踢下线，避免影响其他步骤已登录的主玩家 token。
	type gmProfile struct {
		Gold    int64 `json:"gold"`
		Diamond int64 `json:"diamond"`
		Exp     int64 `json:"exp"`
	}
	readProfile := func(cl *client) (gmProfile, error) {
		var p gmProfile
		r, e := cl.do(http.MethodGet, "/api/v1/player/profile", nil, &p)
		if e != nil {
			return p, e
		}
		if r.Code != 0 {
			return p, fmt.Errorf("get profile: code=%d msg=%s", r.Code, r.Msg)
		}
		return p, nil
	}

	gmClient := &client{base: c.base, hc: c.hc, admin: c.admin}
	gmDevice := fmt.Sprintf("smoke-gm-%d", time.Now().UnixNano())
	var gmLogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = gmClient.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{"device_id": gmDevice}, &gmLogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || gmLogin.Token == "" || gmLogin.PlayerID <= 0 {
		return fmt.Errorf("gm player login: code=%d msg=%s", resp.Code, resp.Msg)
	}
	gmClient.token = gmLogin.Token
	gmPlayerID := gmLogin.PlayerID
	// 新游客的 player 资料由首次读取玩家接口懒创建，这里先触发创建以便总览断言资料字段。
	if _, err := readProfile(gmClient); err != nil {
		return err
	}

	// 39. GM 玩家总览：跨库只读聚合账号/资料/资产/背包/邮件/风控，未带管理 token 应被拒绝。
	type gmOverview struct {
		PlayerID int64 `json:"player_id"`
		Account  struct {
			PlayerID       int64 `json:"player_id"`
			Status         int32 `json:"status"`
			SessionVersion int64 `json:"session_version"`
			MuteUntil      int64 `json:"mute_until"`
			Exists         bool  `json:"exists"`
		} `json:"account"`
		Profile *struct {
			PlayerID int64  `json:"player_id"`
			Nickname string `json:"nickname"`
		} `json:"profile"`
		GoldBalance    int64 `json:"gold_balance"`
		DiamondBalance int64 `json:"diamond_balance"`
		Items          []struct {
			ItemID int32 `json:"item_id"`
			Count  int64 `json:"count"`
		} `json:"items"`
		Mails      []any `json:"mails"`
		RiskEvents []any `json:"risk_events"`
	}
	fetchOverview := func() (*gmOverview, error) {
		var ov gmOverview
		r, e := gmClient.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/players/%d?limit=20", gmPlayerID), nil, &ov)
		if e != nil {
			return nil, e
		}
		if r.Code != 0 {
			return nil, fmt.Errorf("admin overview: code=%d msg=%s", r.Code, r.Msg)
		}
		return &ov, nil
	}
	initialOverview, err := fetchOverview()
	if err != nil {
		return err
	}
	if initialOverview.PlayerID != gmPlayerID || !initialOverview.Account.Exists ||
		initialOverview.Account.PlayerID != gmPlayerID || initialOverview.Profile == nil ||
		initialOverview.Profile.PlayerID != gmPlayerID ||
		initialOverview.GoldBalance != 0 || initialOverview.DiamondBalance != 0 {
		return fmt.Errorf("admin overview initial unexpected: %+v", initialOverview)
	}
	noAuth := &client{base: c.base, hc: c.hc}
	resp, err = noAuth.do(http.MethodGet, fmt.Sprintf("/api/v1/admin/players/%d", gmPlayerID), nil, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("admin overview without admin token was accepted")
	}
	fmt.Printf("39. phase3 admin overview ok: player_id=%d account_exists=%v gold_balance=%d\n",
		gmPlayerID, initialOverview.Account.Exists, initialOverview.GoldBalance)

	// 40. GM 发奖与发邮件：同一 biz_id 幂等重试不重复到账，缺 biz_id 被拒并落失败审计。
	gmBeforeGrant, err := readProfile(gmClient)
	if err != nil {
		return err
	}
	grantBiz := fmt.Sprintf("smoke-gm-grant-%d", time.Now().UnixNano())
	grantBody := map[string]any{
		"biz_id": grantBiz, "gold": 77, "diamond": 11, "exp": 30,
		"items": []map[string]any{{"item_id": 1, "count": 2}},
	}
	var grantReply struct {
		OK      bool   `json:"ok"`
		BizID   string `json:"biz_id"`
		Gold    int64  `json:"gold"`
		Diamond int64  `json:"diamond"`
		Exp     int64  `json:"exp"`
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/rewards", gmPlayerID), grantBody, &grantReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !grantReply.OK || grantReply.BizID != grantBiz ||
		grantReply.Gold != 77 || grantReply.Diamond != 11 || grantReply.Exp != 30 {
		return fmt.Errorf("gm grant reward unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, grantReply)
	}
	gmAfterGrant, err := readProfile(gmClient)
	if err != nil {
		return err
	}
	if gmAfterGrant.Gold != gmBeforeGrant.Gold+77 || gmAfterGrant.Diamond != gmBeforeGrant.Diamond+11 ||
		gmAfterGrant.Exp != gmBeforeGrant.Exp+30 {
		return fmt.Errorf("gm grant balance mismatch: before=%+v after=%+v", gmBeforeGrant, gmAfterGrant)
	}
	if gotItem, err := inventoryItemCount(gmClient, 1); err != nil {
		return err
	} else if gotItem < 2 {
		return fmt.Errorf("gm grant item not credited: count=%d", gotItem)
	}
	// 同一 biz_id 重试：下游按幂等键去重，余额与道具不重复增加。
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/rewards", gmPlayerID), grantBody, &grantReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !grantReply.OK {
		return fmt.Errorf("gm grant retry unexpected: code=%d msg=%s", resp.Code, resp.Msg)
	}
	gmAfterRetry, err := readProfile(gmClient)
	if err != nil {
		return err
	}
	if gmAfterRetry != gmAfterGrant {
		return fmt.Errorf("gm grant retry duplicated balance: before=%+v after=%+v", gmAfterGrant, gmAfterRetry)
	}
	if gotItem, err := inventoryItemCount(gmClient, 1); err != nil {
		return err
	} else if gotItem != 2 {
		return fmt.Errorf("gm grant retry duplicated item: count=%d want 2", gotItem)
	}
	// 缺 biz_id 必须被拒绝（失败也落审计）。
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/rewards", gmPlayerID),
		map[string]any{"gold": 1}, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("gm grant without biz_id was accepted")
	}

	mailBiz := fmt.Sprintf("smoke-gm-mail-%d", time.Now().UnixNano())
	mailBody := map[string]any{
		"biz_id": mailBiz, "title": "GM 补偿", "content": "admin mail smoke",
		"gold": 33, "diamond": 5, "item_id": 1, "item_count": 1, "expire_at": time.Now().Add(24 * time.Hour).Unix(),
	}
	var sendMailReply struct {
		MailID int64  `json:"mail_id"`
		BizID  string `json:"biz_id"`
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/mails", gmPlayerID), mailBody, &sendMailReply)
	if err != nil {
		return err
	}
	if resp.Code != 0 || sendMailReply.MailID <= 0 || sendMailReply.BizID != mailBiz {
		return fmt.Errorf("gm send mail unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, sendMailReply)
	}
	// 同一 biz_id 重复发邮件返回同一 mail_id，不新增邮件。
	var sendMailRetry struct {
		MailID int64  `json:"mail_id"`
		BizID  string `json:"biz_id"`
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/mails", gmPlayerID), mailBody, &sendMailRetry)
	if err != nil {
		return err
	}
	if resp.Code != 0 || sendMailRetry.MailID != sendMailReply.MailID {
		return fmt.Errorf("gm send mail retry not idempotent: first=%+v retry=%+v code=%d", sendMailReply, sendMailRetry, resp.Code)
	}
	var gmMails struct {
		Mails []struct {
			ID      int64  `json:"id"`
			Title   string `json:"title"`
			Gold    int64  `json:"gold"`
			Diamond int64  `json:"diamond"`
			ItemID  int32  `json:"item_id"`
			Claimed bool   `json:"claimed"`
		} `json:"mails"`
	}
	resp, err = gmClient.do(http.MethodGet, "/api/v1/mails", nil, &gmMails)
	if err != nil {
		return err
	}
	mailIdx := -1
	for i := range gmMails.Mails {
		if gmMails.Mails[i].ID == sendMailReply.MailID {
			mailIdx = i
		}
	}
	if resp.Code != 0 || mailIdx < 0 {
		return fmt.Errorf("gm mail not found in player mailbox: code=%d mail_id=%d list=%+v", resp.Code, sendMailReply.MailID, gmMails)
	}
	gmMail := gmMails.Mails[mailIdx]
	if gmMail.Title != "GM 补偿" || gmMail.Gold != 33 || gmMail.Diamond != 5 || gmMail.ItemID != 1 || gmMail.Claimed {
		return fmt.Errorf("gm mail fields unexpected: %+v", gmMail)
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/mails/%d/claim", sendMailReply.MailID), map[string]any{}, nil)
	if err != nil {
		return err
	}
	if resp.Code != 0 {
		return fmt.Errorf("gm mail claim: code=%d msg=%s", resp.Code, resp.Msg)
	}
	if err := waitUntil(6*time.Second, func() (bool, error) {
		n, e := inventoryItemCount(gmClient, 1)
		return n >= 3, e
	}); err != nil {
		return fmt.Errorf("gm mail item not credited: %w", err)
	}
	gmAfterMail, err := readProfile(gmClient)
	if err != nil {
		return err
	}
	if gmAfterMail.Gold != gmAfterGrant.Gold+33 || gmAfterMail.Diamond != gmAfterGrant.Diamond+5 {
		return fmt.Errorf("gm mail claim balance mismatch: before=%+v after=%+v", gmAfterGrant, gmAfterMail)
	}
	// 总览应能读到最新钱包余额/邮件状态；发送失败审计在步骤 42 查询。
	afterOverview, err := fetchOverview()
	if err != nil {
		return err
	}
	if afterOverview.GoldBalance != gmAfterMail.Gold || afterOverview.DiamondBalance != gmAfterMail.Diamond {
		return fmt.Errorf("admin overview balances stale: overview=%+v profile=%+v", afterOverview, gmAfterMail)
	}
	fmt.Printf("40. phase3 admin reward/mail ok: grant +77 gold +11 diamond +30 exp idempotent, mail claimed +33 gold +5 diamond, overview synced\n")

	// 41. 账号控制：禁言/解除、封禁使旧 token 失效且登录被拒、解封与踢下线后重新登录取新 token。
	type gmState struct {
		PlayerID       int64 `json:"player_id"`
		Status         int32 `json:"status"`
		SessionVersion int64 `json:"session_version"`
		MuteUntil      int64 `json:"mute_until"`
		Exists         bool  `json:"exists"`
	}
	type gmControlReply struct {
		State   gmState `json:"state"`
		Changed bool    `json:"changed"`
	}
	var control gmControlReply
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/mute", gmPlayerID),
		map[string]any{"duration_seconds": 3600}, &control)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !control.Changed || control.State.MuteUntil <= time.Now().Unix() {
		return fmt.Errorf("admin mute unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, control)
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/mute", gmPlayerID),
		map[string]any{"duration_seconds": 0}, &control)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !control.Changed || control.State.MuteUntil != 0 {
		return fmt.Errorf("admin unmute unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, control)
	}
	oldTokenClient := &client{base: c.base, hc: c.hc, token: gmClient.token}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/ban", gmPlayerID), map[string]any{}, &control)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !control.Changed || control.State.Status != 1 || control.State.SessionVersion < 2 {
		return fmt.Errorf("admin ban unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, control)
	}
	// 网关对会话快照有 5s 本地缓存，封禁后旧 token 会在本地缓存过期后回源被拒。
	if err := waitUntil(8*time.Second, func() (bool, error) {
		r, e := oldTokenClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
		if e != nil {
			return false, e
		}
		return r.Code != 0, nil
	}); err != nil {
		return fmt.Errorf("banned player old token still accepted: %w", err)
	}
	var blockedLogin struct {
		Token string `json:"token"`
	}
	resp, err = noAuth.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{"device_id": gmDevice}, &blockedLogin)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("banned player guest login was accepted")
	}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/unban", gmPlayerID), map[string]any{}, &control)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !control.Changed || control.State.Status != 0 {
		return fmt.Errorf("admin unban unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, control)
	}
	var gmRelogin struct {
		Token    string `json:"token"`
		PlayerID int64  `json:"player_id"`
	}
	resp, err = noAuth.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{"device_id": gmDevice}, &gmRelogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || gmRelogin.Token == "" || gmRelogin.PlayerID != gmPlayerID {
		return fmt.Errorf("relogin after unban failed: code=%d msg=%s data=%+v", resp.Code, resp.Msg, gmRelogin)
	}
	gmClient.token = gmRelogin.Token
	// 网关本地会话缓存最长 5s，解封后等待新 token 通过校验。
	if err := waitUntil(8*time.Second, func() (bool, error) {
		r, e := gmClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
		if e != nil {
			return false, e
		}
		if r.Code != 0 {
			return false, nil
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("new token rejected after unban: %w", err)
	}
	resp, err = oldTokenClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
	if err != nil {
		return err
	}
	if resp.Code == 0 {
		return fmt.Errorf("pre-ban token accepted after unban")
	}
	kickedTokenClient := &client{base: c.base, hc: c.hc, token: gmClient.token}
	resp, err = gmClient.do(http.MethodPost, fmt.Sprintf("/api/v1/admin/players/%d/kick", gmPlayerID), map[string]any{}, &control)
	if err != nil {
		return err
	}
	if resp.Code != 0 || !control.Changed || control.State.SessionVersion < 3 {
		return fmt.Errorf("admin kick unexpected: code=%d msg=%s data=%+v", resp.Code, resp.Msg, control)
	}
	if err := waitUntil(8*time.Second, func() (bool, error) {
		r, e := kickedTokenClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
		if e != nil {
			return false, e
		}
		return r.Code != 0, nil
	}); err != nil {
		return fmt.Errorf("kicked player old token still accepted: %w", err)
	}
	resp, err = noAuth.do(http.MethodPost, "/api/v1/auth/guest", map[string]string{"device_id": gmDevice}, &gmRelogin)
	if err != nil {
		return err
	}
	if resp.Code != 0 || gmRelogin.Token == "" {
		return fmt.Errorf("relogin after kick failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	gmClient.token = gmRelogin.Token
	if err := waitUntil(8*time.Second, func() (bool, error) {
		r, e := gmClient.do(http.MethodGet, "/api/v1/player/profile", nil, nil)
		if e != nil {
			return false, e
		}
		if r.Code != 0 {
			return false, nil
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("new token rejected after kick relogin: %w", err)
	}
	fmt.Printf("41. phase3 admin account control ok: mute/unmute, ban/unban, kick; old tokens rejected and relogin works\n")

	// 42. GM 审计：成功/失败操作、既有网关管理端写操作均落库，敏感字段脱敏且支持游标分页。
	type auditEntry struct {
		ID           int64  `json:"id"`
		Action       string `json:"action"`
		TargetType   string `json:"target_type"`
		TargetID     int64  `json:"target_id"`
		Operator     string `json:"operator"`
		ParamsJSON   string `json:"params_json"`
		Result       string `json:"result"`
		ErrorMessage string `json:"error_message"`
		ClientIP     string `json:"client_ip"`
		RequestID    string `json:"request_id"`
	}
	fetchAudits := func(query string) (*struct {
		Entries      []auditEntry `json:"entries"`
		HasMore      bool         `json:"has_more"`
		NextBeforeID int64        `json:"next_before_id"`
	}, error) {
		var out struct {
			Entries      []auditEntry `json:"entries"`
			HasMore      bool         `json:"has_more"`
			NextBeforeID int64        `json:"next_before_id"`
		}
		r, e := gmClient.do(http.MethodGet, "/api/v1/admin/audit-logs?"+query, nil, &out)
		if e != nil {
			return nil, e
		}
		if r.Code != 0 {
			return nil, fmt.Errorf("list audit logs: code=%d msg=%s", r.Code, r.Msg)
		}
		return &out, nil
	}
	grantAudits, err := fetchAudits(fmt.Sprintf("action=grant_reward&target_type=player&target_id=%d&limit=20", gmPlayerID))
	if err != nil {
		return err
	}
	successCount, failedCount := 0, 0
	for _, e := range grantAudits.Entries {
		if e.TargetID != gmPlayerID || e.Operator != "admin_token" || e.RequestID == "" || e.ClientIP == "" {
			return fmt.Errorf("grant audit entry metadata unexpected: %+v", e)
		}
		if strings.Contains(e.ParamsJSON, c.admin) {
			return fmt.Errorf("grant audit leaked admin token: %+v", e)
		}
		switch e.Result {
		case "success":
			successCount++
		case "failed":
			failedCount++
		}
	}
	if successCount < 2 || failedCount < 1 {
		return fmt.Errorf("grant audit result counts unexpected: success=%d failed=%d entries=%+v",
			successCount, failedCount, grantAudits.Entries)
	}
	// 游标分页：limit=1 仅返回 1 条且给出 next_before_id，下一页继续取更早记录。
	page1, err := fetchAudits(fmt.Sprintf("action=grant_reward&target_id=%d&limit=1", gmPlayerID))
	if err != nil {
		return err
	}
	if len(page1.Entries) != 1 || !page1.HasMore || page1.NextBeforeID != page1.Entries[0].ID {
		return fmt.Errorf("audit page1 unexpected: %+v", page1)
	}
	page2, err := fetchAudits(fmt.Sprintf("action=grant_reward&target_id=%d&limit=1&before_id=%d", gmPlayerID, page1.NextBeforeID))
	if err != nil {
		return err
	}
	if len(page2.Entries) != 1 || page2.Entries[0].ID >= page1.Entries[0].ID {
		return fmt.Errorf("audit page2 unexpected: %+v", page2)
	}
	mailAudits, err := fetchAudits(fmt.Sprintf("action=send_mail&target_type=player&target_id=%d&limit=5", gmPlayerID))
	if err != nil {
		return err
	}
	if len(mailAudits.Entries) == 0 || mailAudits.Entries[0].Result != "success" {
		return fmt.Errorf("send_mail audit missing: %+v", mailAudits)
	}
	for _, action := range []string{"mute_account", "ban_account", "unban_account", "kick_account"} {
		entries, err := fetchAudits(fmt.Sprintf("action=%s&target_type=player&target_id=%d&limit=5", action, gmPlayerID))
		if err != nil {
			return err
		}
		if len(entries.Entries) == 0 || entries.Entries[0].Action != action {
			return fmt.Errorf("account audit %s missing: %+v", action, entries)
		}
	}
	// 步骤 35 的既有网关管理端创建全服邮件应已通过 admin.RecordAudit 补充落库。
	legacyAudits, err := fetchAudits("action=create_global_mail&target_type=global_mail&limit=5")
	if err != nil {
		return err
	}
	if len(legacyAudits.Entries) == 0 {
		return fmt.Errorf("legacy create_global_mail audit missing: %+v", legacyAudits)
	}
	legacyAudit := legacyAudits.Entries[0]
	if legacyAudit.Operator != "admin_token" || legacyAudit.Result != "success" ||
		legacyAudit.RequestID == "" || legacyAudit.ClientIP == "" ||
		!strings.Contains(legacyAudit.ParamsJSON, `"title"`) ||
		!strings.Contains(legacyAudit.ParamsJSON, `"reward_json"`) ||
		strings.Contains(legacyAudit.ParamsJSON, c.admin) {
		return fmt.Errorf("legacy create_global_mail audit unexpected: %+v", legacyAudit)
	}
	fmt.Printf("42. phase3 admin audit logs ok: grant success=%d failed=%d, mail/account/legacy actions persisted, pagination works\n",
		successCount, failedCount)

	// 43-49. 阶段三批次 D：社交功能（配置审批、好友/体力、公会、聊天治理、助战、Boss 与审计）。
	if err := runSocialSmoke(c, login.PlayerID, gmClient, gmPlayerID); err != nil {
		return err
	}

	// 50-54. 阶段三批次 C：异步竞技场（防守阵容、赛季管理、挑战强制重放、积分战报排行与结算审计）。
	if err := runArenaSmoke(c, login.PlayerID, gmClient, gmPlayerID); err != nil {
		return err
	}

	return nil
}

// walletGold 查询当前玩家的金币钱包余额。
func walletGold(c *client) (int64, error) {
	var w struct {
		Balance int64 `json:"balance"`
	}
	resp, err := c.do(http.MethodGet, "/api/v1/wallet/balance", nil, &w)
	if err != nil {
		return 0, err
	}
	if resp.Code != 0 {
		return 0, fmt.Errorf("wallet balance: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return w.Balance, nil
}

// inventoryItemCount 查询当前玩家某道具的数量，不存在时返回 0。
func inventoryItemCount(c *client, itemID int32) (int64, error) {
	var inv struct {
		Items []struct {
			ItemID int32 `json:"item_id"`
			Count  int64 `json:"count"`
		} `json:"items"`
	}
	resp, err := c.do(http.MethodGet, "/api/v1/inventory", nil, &inv)
	if err != nil {
		return 0, err
	}
	if resp.Code != 0 {
		return 0, fmt.Errorf("get inventory: code=%d msg=%s", resp.Code, resp.Msg)
	}
	for _, it := range inv.Items {
		if it.ItemID == itemID {
			return it.Count, nil
		}
	}
	return 0, nil
}

// waitUntil 轮询直到 check 返回 true 或超时，用于等待异步事件驱动的进度落库。
func waitUntil(timeout time.Duration, check func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := check()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout after %s", timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func startBattle(c *client) (*startData, error) {
	return startBattleStage(c, 1)
}

func startBattleStage(c *client, stageID int32) (*startData, error) {
	var start startData
	resp, err := c.do(http.MethodPost, "/api/v1/battle/start", map[string]any{"stage_id": stageID}, &start)
	if err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("battle start: code=%d msg=%s", resp.Code, resp.Msg)
	}
	if start.BattleID == "" || start.Seed == 0 || start.ConfigJSON == "" {
		return nil, fmt.Errorf("battle start returned empty data")
	}
	return &start, nil
}

// phase2Actions 构造关卡 4 的通关操作序列：
// 先在三个塔位建造连锁魔法塔/范围炮塔/连锁魔法塔，提前召唤飞行波，
// 再在敌人密集路段释放两次陨石技能。
func phase2Actions() []engine.Action {
	return []engine.Action{
		{Tick: 0, Type: engine.ActionBuild, SlotID: 1, Param: 2},
		{Tick: 5, Type: engine.ActionBuild, SlotID: 0, Param: 1},
		{Tick: 10, Type: engine.ActionBuild, SlotID: 2, Param: 2},
		{Tick: 40, Type: engine.ActionCallWave, Param: 1},
		{Tick: 55, Type: engine.ActionSkill, Param: 1, TargetX: 800 * engine.Scale, TargetY: 500 * engine.Scale},
		{Tick: 110, Type: engine.ActionSkill, Param: 1, TargetX: 1000 * engine.Scale, TargetY: 500 * engine.Scale},
	}
}

// sampleActions 构造一段对默认关卡合法的操作序列：造两座塔并升级第一座。
func sampleActions() []engine.Action {
	return []engine.Action{
		{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1},
		{Tick: 10, Type: engine.ActionBuild, SlotID: 1, Param: 1},
		{Tick: 20, Type: engine.ActionUpgrade, SlotID: 0},
	}
}
