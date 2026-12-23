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
	ConfigJSON    string `json:"config_json"`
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
	start, err := startBattle(c)
	if err != nil {
		return err
	}
	fmt.Printf("3. battle start ok: battle_id=%s config_version=%d\n", start.BattleID, start.ConfigVersion)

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
	return nil
}

func startBattle(c *client) (*startData, error) {
	var start startData
	resp, err := c.do(http.MethodPost, "/api/v1/battle/start", map[string]any{"stage_id": 1}, &start)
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

// sampleActions 构造一段对默认关卡合法的操作序列：造两座塔并升级第一座。
func sampleActions() []engine.Action {
	return []engine.Action{
		{Tick: 0, Type: engine.ActionBuild, SlotID: 0, Param: 1},
		{Tick: 10, Type: engine.ActionBuild, SlotID: 1, Param: 1},
		{Tick: 20, Type: engine.ActionUpgrade, SlotID: 0},
	}
}
