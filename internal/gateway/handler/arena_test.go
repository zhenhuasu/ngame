package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	"ngame/internal/gateway/client"
	"ngame/pkg/config"
)

// fakeArenaClient 记录网关转发给 arena 服务的请求并返回预设响应。
type fakeArenaClient struct {
	arenav1.ArenaClient
	lastSaveDefense *arenav1.SaveDefenseRequest
	lastCreate      *arenav1.AdminCreateSeasonRequest
	lastStatus      *arenav1.AdminUpdateSeasonStatusRequest
	lastSettle      *arenav1.AdminSettleSeasonRequest
}

func (f *fakeArenaClient) SaveDefense(_ context.Context, req *arenav1.SaveDefenseRequest, _ ...grpc.CallOption) (*arenav1.ArenaDefense, error) {
	f.lastSaveDefense = req
	return &arenav1.ArenaDefense{
		PlayerId: req.GetPlayerId(), SeasonId: req.GetSeasonId(), Version: 1,
		StageId: req.GetStageId(), Towers: req.GetTowers(),
	}, nil
}

func (f *fakeArenaClient) AdminCreateSeason(_ context.Context, req *arenav1.AdminCreateSeasonRequest, _ ...grpc.CallOption) (*arenav1.ArenaSeason, error) {
	f.lastCreate = req
	return &arenav1.ArenaSeason{SeasonId: 9001, Name: req.GetName(), Status: "active"}, nil
}

func (f *fakeArenaClient) AdminUpdateSeasonStatus(_ context.Context, req *arenav1.AdminUpdateSeasonStatusRequest, _ ...grpc.CallOption) (*arenav1.ArenaSeason, error) {
	f.lastStatus = req
	return &arenav1.ArenaSeason{SeasonId: req.GetSeasonId(), Status: req.GetStatus()}, nil
}

func (f *fakeArenaClient) AdminSettleSeason(_ context.Context, req *arenav1.AdminSettleSeasonRequest, _ ...grpc.CallOption) (*arenav1.AdminSettleSeasonReply, error) {
	f.lastSettle = req
	return &arenav1.AdminSettleSeasonReply{Ok: true, Rewarded: 3, SnapshotRows: 5}, nil
}

// fakeArenaSettleBattleClient 记录结算请求并返回可配置的竞技场结算结果。
type fakeArenaSettleBattleClient struct {
	battlev1.BattleClient
	last   *battlev1.SettleRequest
	reply  *battlev1.SettleReply
	verify bool
}

func (f *fakeArenaSettleBattleClient) Settle(_ context.Context, req *battlev1.SettleRequest, _ ...grpc.CallOption) (*battlev1.SettleReply, error) {
	f.last = req
	if f.reply != nil {
		return f.reply, nil
	}
	return &battlev1.SettleReply{Verified: f.verify}, nil
}

// TestSettleBattleArenaFieldsPassthrough 验证竞技场结算透传 destroyed_towers/defense_base_hp，
// 并在响应中返回 won/拆塔数/防守基地剩余血量；被拒时映射为参数错误业务码。
func TestSettleBattleArenaFieldsPassthrough(t *testing.T) {
	battle := &fakeArenaSettleBattleClient{reply: &battlev1.SettleReply{
		Verified: true, Stars: 3, Won: true, DestroyedTowers: 1, DefenseBaseHp: 0,
	}}
	h := New(&client.Clients{Battle: battle}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodPost, "/battle/settle", h.SettleBattle)
	body := `{"battle_id":"b-arena","actions":[{"tick":0,"type":6,"param":1,"slot_id":0}],` +
		`"claimed_result":{"won":true,"stars":3,"killed":1,"leaked":10,"base_hp":0,"ticks":300,"gold":330,` +
		`"destroyed_towers":1,"defense_base_hp":0}}`
	w := doSocialJSON(r, http.MethodPost, "/battle/settle", body)
	if w.Code != http.StatusOK {
		t.Fatalf("settle status=%d body=%s", w.Code, w.Body.String())
	}
	if battle.last == nil || battle.last.GetPlayerId() != 42 || battle.last.GetBattleId() != "b-arena" {
		t.Fatalf("settle request not forwarded: %+v", battle.last)
	}
	claimed := battle.last.GetClaimedResult()
	if claimed == nil || !claimed.GetWon() || claimed.GetDestroyedTowers() != 1 || claimed.GetDefenseBaseHp() != 0 {
		t.Fatalf("arena claimed result fields not forwarded: %+v", claimed)
	}
	if len(battle.last.GetActions()) != 1 || battle.last.GetActions()[0].GetType() != 6 {
		t.Fatalf("arena deploy action not forwarded: %+v", battle.last.GetActions())
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Verified        bool  `json:"verified"`
			Won             bool  `json:"won"`
			DestroyedTowers int32 `json:"destroyed_towers"`
			DefenseBaseHP   int64 `json:"defense_base_hp"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode settle resp: %v", err)
	}
	if resp.Code != 0 || !resp.Data.Verified || !resp.Data.Won ||
		resp.Data.DestroyedTowers != 1 || resp.Data.DefenseBaseHP != 0 {
		t.Fatalf("arena settle response unexpected: %s", w.Body.String())
	}

	// 校验失败（Verified=false）网关返回业务错误，不暴露 200 成功。
	battle.reply = &battlev1.SettleReply{Verified: false, Reason: "result mismatch"}
	w = doSocialJSON(r, http.MethodPost, "/battle/settle", body)
	resp.Code = 0
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rejected resp: %v", err)
	}
	if resp.Code == 0 {
		t.Fatalf("verified=false should fail with business error: %s", w.Body.String())
	}
}

// TestArenaPlayerAndAdminForwarding 验证玩家防守请求与管理员赛季运营请求的字段/身份透传。
func TestArenaPlayerAndAdminForwarding(t *testing.T) {
	arena := &fakeArenaClient{}
	h := New(&client.Clients{Arena: arena}, config.RiskConfig{}, nil, zap.NewNop())

	// 玩家保存防守：网关透传 player_id、槽位/塔 ID 与技能，等级由 arena 服务按库存覆写。
	r := newHandlerTestEngine(h, http.MethodPost, "/arena/defense", h.SaveArenaDefense)
	w := doSocialJSON(r, http.MethodPost, "/arena/defense",
		`{"season_id":7,"stage_id":1,"towers":[{"slot_id":0,"tower_id":1,"level":99}],"skill_ids":[2]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("save defense status=%d body=%s", w.Code, w.Body.String())
	}
	req := arena.lastSaveDefense
	if req == nil || req.GetPlayerId() != 42 || req.GetSeasonId() != 7 || req.GetStageId() != 1 ||
		len(req.GetTowers()) != 1 || req.GetTowers()[0].GetTowerId() != 1 || len(req.GetSkillIds()) != 1 {
		t.Fatalf("save defense request unexpected: %+v", req)
	}

	// 管理端写操作提取会话管理员 operator_id/operator/request_id，供 arena 二次鉴权与审计。
	adminR := socialAdminTestEngine(h, http.MethodPost, "/admin/arena/seasons/:season_id/status", h.AdminUpdateArenaSeasonStatus)
	w = doSocialJSON(adminR, http.MethodPost, "/admin/arena/seasons/9001/status", `{"status":"disabled"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin status status=%d body=%s", w.Code, w.Body.String())
	}
	if arena.lastStatus == nil || arena.lastStatus.GetSeasonId() != 9001 ||
		arena.lastStatus.GetStatus() != "disabled" || arena.lastStatus.GetOperatorId() != 7001 ||
		arena.lastStatus.GetOperator() != "admin1" || arena.lastStatus.GetRequestId() != "req-admin-1" {
		t.Fatalf("admin status request unexpected: %+v", arena.lastStatus)
	}

	adminSettle := socialAdminTestEngine(h, http.MethodPost, "/admin/arena/seasons/:season_id/settle", h.AdminSettleArenaSeason)
	w = doSocialJSON(adminSettle, http.MethodPost, "/admin/arena/seasons/9001/settle", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin settle status=%d body=%s", w.Code, w.Body.String())
	}
	if arena.lastSettle == nil || arena.lastSettle.GetSeasonId() != 9001 ||
		arena.lastSettle.GetOperatorId() != 7001 || arena.lastSettle.GetOperator() != "admin1" {
		t.Fatalf("admin settle request unexpected: %+v", arena.lastSettle)
	}

	adminCreate := socialAdminTestEngine(h, http.MethodPost, "/admin/arena/seasons", h.AdminCreateArenaSeason)
	w = doSocialJSON(adminCreate, http.MethodPost, "/admin/arena/seasons",
		`{"name":"S1","start_at":100,"end_at":200,"stage_id":1,"reward_rules_json":"[]"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin create status=%d body=%s", w.Code, w.Body.String())
	}
	if arena.lastCreate == nil || arena.lastCreate.GetName() != "S1" ||
		arena.lastCreate.GetStageId() != 1 || arena.lastCreate.GetOperatorId() != 7001 {
		t.Fatalf("admin create request unexpected: %+v", arena.lastCreate)
	}
}
