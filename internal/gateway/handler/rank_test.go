package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	rankv1 "ngame/api/gen/go/rank/v1"
	"ngame/internal/gateway/client"
	"ngame/pkg/config"
)

// fakeRankClient 记录网关转发的赛季榜请求并返回预设结果，用于验证参数透传与响应字段。
type fakeRankClient struct {
	rankv1.RankClient
	lastTop       *rankv1.GetTopRequest
	lastSeason    *rankv1.GetSeasonRankRequest
	lastSnapshots *rankv1.ListSeasonSnapshotsRequest
	lastCreate    *rankv1.CreateSeasonRequest
	lastStatus    *rankv1.UpdateSeasonStatusRequest
	lastSettle    *rankv1.SettleSeasonRequest
}

func (f *fakeRankClient) GetTop(_ context.Context, req *rankv1.GetTopRequest, _ ...grpc.CallOption) (*rankv1.GetTopReply, error) {
	f.lastTop = req
	return &rankv1.GetTopReply{
		Entries:      []*rankv1.RankEntry{{PlayerId: 42, Score: 2_999_900, Rank: 1}},
		SeasonId:     req.GetSeasonId(),
		SelfPlayerId: req.GetPlayerId(),
		SelfRank:     1,
		SelfScore:    2_999_900,
	}, nil
}

func (f *fakeRankClient) GetSeasonRank(_ context.Context, req *rankv1.GetSeasonRankRequest, _ ...grpc.CallOption) (*rankv1.GetSeasonRankReply, error) {
	f.lastSeason = req
	return &rankv1.GetSeasonRankReply{
		Season: &rankv1.SeasonInfo{
			SeasonId: req.GetSeasonId(), Name: "S1", StartAt: 100, EndAt: 200,
			Modes: []string{"normal", "challenge"}, TopN: 10, Status: "active",
		},
		Entries:      []*rankv1.RankEntry{{PlayerId: 42, Score: 7, Rank: 1}},
		SelfPlayerId: req.GetPlayerId(),
		SelfRank:     1,
		SelfScore:    7,
	}, nil
}

func (f *fakeRankClient) ListSeasonSnapshots(_ context.Context, req *rankv1.ListSeasonSnapshotsRequest, _ ...grpc.CallOption) (*rankv1.ListSeasonSnapshotsReply, error) {
	f.lastSnapshots = req
	return &rankv1.ListSeasonSnapshotsReply{
		Entries:  []*rankv1.SnapshotEntry{{Rank: 1, PlayerId: 42, Score: 7}},
		Total:    3,
		Page:     req.GetPage(),
		PageSize: req.GetPageSize(),
	}, nil
}

func (f *fakeRankClient) CreateSeason(_ context.Context, req *rankv1.CreateSeasonRequest, _ ...grpc.CallOption) (*rankv1.CreateSeasonReply, error) {
	f.lastCreate = req
	return &rankv1.CreateSeasonReply{Season: &rankv1.SeasonInfo{
		SeasonId: 123, Name: req.GetName(), StartAt: req.GetStartAt(), EndAt: req.GetEndAt(),
		Modes: req.GetModes(), RewardRulesJson: req.GetRewardRulesJson(), TopN: req.GetTopN(), Status: "active",
	}}, nil
}

func (f *fakeRankClient) UpdateSeasonStatus(_ context.Context, req *rankv1.UpdateSeasonStatusRequest, _ ...grpc.CallOption) (*rankv1.UpdateSeasonStatusReply, error) {
	f.lastStatus = req
	return &rankv1.UpdateSeasonStatusReply{Season: &rankv1.SeasonInfo{
		SeasonId: req.GetSeasonId(), Name: "S1", Status: req.GetStatus(),
	}}, nil
}

func (f *fakeRankClient) SettleSeason(_ context.Context, req *rankv1.SettleSeasonRequest, _ ...grpc.CallOption) (*rankv1.SettleSeasonReply, error) {
	f.lastSettle = req
	return &rankv1.SettleSeasonReply{Ok: true, Rewarded: 3, SnapshotRows: 7}, nil
}

// TestGetTopHandlerCompat 验证旧排行接口支持 season/limit 透传并带出自身排名字段。
func TestGetTopHandlerCompat(t *testing.T) {
	rank := &fakeRankClient{}
	h := New(&client.Clients{Rank: rank}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/rank/:stage_id", h.GetTop)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/rank/1?season=123&limit=5", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("get top status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastTop == nil || rank.lastTop.GetStageId() != 1 || rank.lastTop.GetSeasonId() != 123 ||
		rank.lastTop.GetLimit() != 5 || rank.lastTop.GetPlayerId() != 42 {
		t.Fatalf("get top request unexpected: %+v", rank.lastTop)
	}
	for _, want := range []string{`"season_id":123`, `"self_rank":1`, `"self_score":2999900`, `"entries":[`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("get top body missing %s: %s", want, w.Body.String())
		}
	}
}

// TestGetSeasonRankAndSnapshotsHandlers 验证赛季多维榜与历史快照分页的 query 解析与透传。
func TestGetSeasonRankAndSnapshotsHandlers(t *testing.T) {
	rank := &fakeRankClient{}
	h := New(&client.Clients{Rank: rank}, config.RiskConfig{}, nil, zap.NewNop())

	engine := newHandlerTestEngine(h, http.MethodGet, "/rank/seasons/:season_id", h.GetSeasonRank)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/rank/seasons/123?board=stage&stage_id=7&limit=3", nil)
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("season rank status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastSeason == nil || rank.lastSeason.GetSeasonId() != 123 ||
		rank.lastSeason.GetBoard() != rankv1.RankBoard_RANK_BOARD_STAGE ||
		rank.lastSeason.GetStageId() != 7 || rank.lastSeason.GetLimit() != 3 ||
		rank.lastSeason.GetPlayerId() != 42 {
		t.Fatalf("season rank request unexpected: %+v", rank.lastSeason)
	}
	if !strings.Contains(w.Body.String(), `"season_id":123`) || !strings.Contains(w.Body.String(), `"self_rank":1`) {
		t.Fatalf("season rank body unexpected: %s", w.Body.String())
	}

	// 非法 board 应返回参数错误，不调用下游。
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/rank/seasons/123?board=unknown", nil)
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("invalid board should return invalid argument: status=%d body=%s", w.Code, w.Body.String())
	}

	engineSnap := newHandlerTestEngine(h, http.MethodGet, "/rank/seasons/:season_id/snapshots", h.ListSeasonSnapshots)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/rank/seasons/123/snapshots?board=mode&mode=challenge&page=2&page_size=10", nil)
	engineSnap.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("snapshots status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastSnapshots == nil || rank.lastSnapshots.GetBoard() != rankv1.RankBoard_RANK_BOARD_MODE ||
		rank.lastSnapshots.GetMode() != "challenge" || rank.lastSnapshots.GetPage() != 2 ||
		rank.lastSnapshots.GetPageSize() != 10 {
		t.Fatalf("snapshots request unexpected: %+v", rank.lastSnapshots)
	}
	if !strings.Contains(w.Body.String(), `"total":3`) || !strings.Contains(w.Body.String(), `"page":2`) {
		t.Fatalf("snapshots body unexpected: %s", w.Body.String())
	}
}

// TestCreateAndSettleRankSeasonHandlers 验证管理端创建赛季/手动结算透传参数并输出审计日志。
func TestCreateAndSettleRankSeasonHandlers(t *testing.T) {
	rank := &fakeRankClient{}
	core, logs := observer.New(zap.InfoLevel)
	h := New(&client.Clients{Rank: rank}, config.RiskConfig{}, nil, zap.New(core))

	r := newHandlerTestEngine(h, http.MethodPost, "/admin/rank/seasons", h.CreateRankSeason)
	body := `{"name":"S1","start_at":100,"end_at":200,"modes":["normal"],"reward_rules_json":"[{\"rank_from\":1,\"rank_to\":1,\"reward\":{\"gold\":10}}]","top_n":10}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/rank/seasons", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", "super-secret-admin-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"season_id":123`) {
		t.Fatalf("create season response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastCreate == nil || rank.lastCreate.GetName() != "S1" || rank.lastCreate.GetEndAt() != 200 ||
		len(rank.lastCreate.GetModes()) != 1 || rank.lastCreate.GetTopN() != 10 {
		t.Fatalf("create season request unexpected: %+v", rank.lastCreate)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("audit log entries=%d want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["audit_action"] != "create_rank_season" || fields["season_id"] != int64(123) || fields["request_id"] != "req-test-1" {
		t.Fatalf("create season audit fields unexpected: %+v", fields)
	}
	for k, v := range fields {
		if strings.Contains(k, "token") || strings.Contains(strings.ToLower(fmt.Sprint(v)), "super-secret") {
			t.Fatalf("audit log leaked admin token field %s=%v", k, v)
		}
	}

	rSettle := newHandlerTestEngine(h, http.MethodPost, "/admin/rank/seasons/:season_id/settle", h.SettleRankSeason)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/rank/seasons/123/settle", nil)
	rSettle.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rewarded":3`) || !strings.Contains(w.Body.String(), `"snapshot_rows":7`) {
		t.Fatalf("settle season response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastSettle == nil || rank.lastSettle.GetSeasonId() != 123 {
		t.Fatalf("settle season request unexpected: %+v", rank.lastSettle)
	}
	entries = logs.All()
	if len(entries) != 2 || entries[1].ContextMap()["audit_action"] != "settle_rank_season" {
		t.Fatalf("settle audit log unexpected: %+v", entries)
	}
}

// TestUpdateRankSeasonStatusHandler 验证管理端启停赛季的参数校验、透传与审计日志。
func TestUpdateRankSeasonStatusHandler(t *testing.T) {
	rank := &fakeRankClient{}
	core, logs := observer.New(zap.InfoLevel)
	h := New(&client.Clients{Rank: rank}, config.RiskConfig{}, nil, zap.New(core))
	r := newHandlerTestEngine(h, http.MethodPost, "/admin/rank/seasons/:season_id/status", h.UpdateRankSeasonStatus)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/rank/seasons/123/status", strings.NewReader(`{"status":"disabled"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"disabled"`) {
		t.Fatalf("update season status response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if rank.lastStatus == nil || rank.lastStatus.GetSeasonId() != 123 || rank.lastStatus.GetStatus() != "disabled" {
		t.Fatalf("update season status request unexpected: %+v", rank.lastStatus)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("audit log entries=%d want 1", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["audit_action"] != "update_rank_season_status" || fields["season_id"] != int64(123) || fields["status"] != "disabled" || fields["request_id"] != "req-test-1" {
		t.Fatalf("update season status audit fields unexpected: %+v", fields)
	}

	// 缺少 status 字段应返回参数错误，不调用下游。
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/rank/seasons/123/status", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("missing status should return invalid argument: status=%d body=%s", w.Code, w.Body.String())
	}
}
