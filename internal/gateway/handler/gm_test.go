package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/gateway/client"
	"ngame/pkg/config"
)

// fakeAdminClient 记录网关转发到 admin 服务的全部请求，便于断言参数与审计上下文。
type fakeAdminClient struct {
	adminv1.AdminClient
	overviewReq  *adminv1.GetPlayerOverviewRequest
	overviewResp *adminv1.PlayerOverviewReply
	grantReq     *adminv1.GrantRewardRequest
	mailReq      *adminv1.SendPlayerMailRequest
	banReq       *adminv1.BanAccountRequest
	unbanReq     *adminv1.UnbanAccountRequest
	kickReq      *adminv1.KickAccountRequest
	muteReq      *adminv1.MuteAccountRequest
	unlockReq    *adminv1.UnlockLoginRequest
	listReq      *adminv1.ListAuditLogsRequest
	listResp     *adminv1.ListAuditLogsReply
	auditReq     *adminv1.RecordAuditRequest
	auditCalls   int
	auditErr     error
	err          error
}

func (f *fakeAdminClient) GetPlayerOverview(_ context.Context, req *adminv1.GetPlayerOverviewRequest, _ ...grpc.CallOption) (*adminv1.PlayerOverviewReply, error) {
	f.overviewReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.overviewResp != nil {
		return f.overviewResp, nil
	}
	return &adminv1.PlayerOverviewReply{
		PlayerId: req.GetPlayerId(),
		Account: &adminv1.AccountState{
			PlayerId: req.GetPlayerId(), SessionVersion: 1, Exists: true,
		},
		Profile:        &adminv1.PlayerProfileInfo{PlayerId: req.GetPlayerId(), Nickname: "勇者", Level: 3},
		GoldBalance:    500,
		DiamondBalance: 60,
		Items:          []*adminv1.ItemStackInfo{{ItemId: 1, Count: 2}},
		RiskEvents:     []*adminv1.RiskEventInfo{{Id: 9, EventType: "result_mismatch"}},
	}, nil
}

func (f *fakeAdminClient) GrantReward(_ context.Context, req *adminv1.GrantRewardRequest, _ ...grpc.CallOption) (*adminv1.GrantRewardReply, error) {
	f.grantReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.GrantRewardReply{
		Ok: true, BizId: req.GetBizId(), Gold: req.GetGold(),
		Diamond: req.GetDiamond(), Exp: req.GetExp(), Items: req.GetItems(),
	}, nil
}

func (f *fakeAdminClient) SendMail(_ context.Context, req *adminv1.SendPlayerMailRequest, _ ...grpc.CallOption) (*adminv1.SendPlayerMailReply, error) {
	f.mailReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.SendPlayerMailReply{MailId: 9001, BizId: req.GetBizId()}, nil
}

func (f *fakeAdminClient) BanAccount(_ context.Context, req *adminv1.BanAccountRequest, _ ...grpc.CallOption) (*adminv1.AccountControlReply, error) {
	f.banReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.AccountControlReply{
		State:   &adminv1.AccountState{PlayerId: req.GetPlayerId(), Status: 1, SessionVersion: 2, Exists: true},
		Changed: true,
	}, nil
}

func (f *fakeAdminClient) UnbanAccount(_ context.Context, req *adminv1.UnbanAccountRequest, _ ...grpc.CallOption) (*adminv1.AccountControlReply, error) {
	f.unbanReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.AccountControlReply{
		State:   &adminv1.AccountState{PlayerId: req.GetPlayerId(), Status: 0, SessionVersion: 3, Exists: true},
		Changed: true,
	}, nil
}

func (f *fakeAdminClient) KickAccount(_ context.Context, req *adminv1.KickAccountRequest, _ ...grpc.CallOption) (*adminv1.AccountControlReply, error) {
	f.kickReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.AccountControlReply{
		State:   &adminv1.AccountState{PlayerId: req.GetPlayerId(), SessionVersion: 4, Exists: true},
		Changed: true,
	}, nil
}

func (f *fakeAdminClient) MuteAccount(_ context.Context, req *adminv1.MuteAccountRequest, _ ...grpc.CallOption) (*adminv1.AccountControlReply, error) {
	f.muteReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.AccountControlReply{
		State: &adminv1.AccountState{
			PlayerId: req.GetPlayerId(), SessionVersion: 4, MuteUntil: 123456, Exists: true,
		},
		Changed: true,
	}, nil
}

func (f *fakeAdminClient) UnlockLogin(_ context.Context, req *adminv1.UnlockLoginRequest, _ ...grpc.CallOption) (*adminv1.UnlockLoginReply, error) {
	f.unlockReq = req
	if f.err != nil {
		return nil, f.err
	}
	return &adminv1.UnlockLoginReply{
		Ok: true, PlayerId: req.GetPlayerId(), Username: "alice", WasLocked: true,
	}, nil
}

func (f *fakeAdminClient) ListAuditLogs(_ context.Context, req *adminv1.ListAuditLogsRequest, _ ...grpc.CallOption) (*adminv1.ListAuditLogsReply, error) {
	f.listReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.listResp != nil {
		return f.listResp, nil
	}
	return &adminv1.ListAuditLogsReply{
		Entries: []*adminv1.AuditLogEntry{{
			Id: 10, Action: "grant_reward", TargetType: "player", TargetId: 1001,
			Operator: "admin_token", ParamsJson: `{"gold":10}`, Result: "success",
		}},
		HasMore:      true,
		NextBeforeId: 10,
	}, nil
}

func (f *fakeAdminClient) RecordAudit(_ context.Context, req *adminv1.RecordAuditRequest, _ ...grpc.CallOption) (*adminv1.RecordAuditReply, error) {
	f.auditReq = req
	f.auditCalls++
	if f.auditErr != nil {
		return nil, f.auditErr
	}
	return &adminv1.RecordAuditReply{Id: 1}, nil
}

// decodeData 解析统一响应体的 data 字段。
func decodeData(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var resp struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v body=%s", err, string(body))
	}
	if resp.Code != 0 {
		t.Fatalf("response code=%d msg=%s", resp.Code, resp.Msg)
	}
	return resp.Data
}

// TestAdminPlayerOverviewHandler 验证玩家总览路径参数/limit 转发与响应字段齐全。
func TestAdminPlayerOverviewHandler(t *testing.T) {
	adm := &fakeAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/admin/players/:player_id", h.GetAdminPlayerOverview)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/players/1001?limit=30", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.overviewReq == nil || adm.overviewReq.GetPlayerId() != 1001 || adm.overviewReq.GetLimit() != 30 {
		t.Fatalf("overview request unexpected: %+v", adm.overviewReq)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["gold_balance"] != float64(500) || data["diamond_balance"] != float64(60) {
		t.Fatalf("overview balance unexpected: %+v", data)
	}
	profile, _ := data["profile"].(map[string]any)
	if profile == nil || profile["nickname"] != "勇者" {
		t.Fatalf("overview profile unexpected: %+v", data)
	}
	if items, _ := data["items"].([]any); len(items) != 1 {
		t.Fatalf("overview items unexpected: %+v", data)
	}
	if risk, _ := data["risk_events"].([]any); len(risk) != 1 {
		t.Fatalf("overview risk events unexpected: %+v", data)
	}

	// 非法 ID 与 limit 不应调用下游。
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/players/abc", nil))
	if !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("invalid player_id should fail: body=%s", w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/players/1001?limit=x", nil))
	if !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("invalid limit should fail: body=%s", w.Body.String())
	}
}

// TestAdminRewardAndMailHandlers 验证发奖/发邮件的字段透传与审计上下文。
func TestAdminRewardAndMailHandlers(t *testing.T) {
	adm := &fakeAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())

	r := newHandlerTestEngine(h, http.MethodPost, "/admin/players/:player_id/rewards", h.GrantAdminReward)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/players/1001/rewards", strings.NewReader(
		`{"biz_id":"biz-1","gold":10,"diamond":5,"exp":20,"items":[{"item_id":1,"count":2}]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("grant status=%d body=%s", w.Code, w.Body.String())
	}
	gr := adm.grantReq
	if gr == nil || gr.GetPlayerId() != 1001 || gr.GetBizId() != "biz-1" || gr.GetGold() != 10 ||
		gr.GetDiamond() != 5 || gr.GetExp() != 20 || len(gr.GetItems()) != 1 ||
		gr.GetItems()[0].GetItemId() != 1 || gr.GetItems()[0].GetCount() != 2 {
		t.Fatalf("grant request unexpected: %+v", gr)
	}
	if gr.GetAudit().GetOperator() != "admin_token" || gr.GetAudit().GetRequestId() != "req-test-1" ||
		gr.GetAudit().GetClientIp() == "" {
		t.Fatalf("grant audit meta unexpected: %+v", gr.GetAudit())
	}
	data := decodeData(t, w.Body.Bytes())
	if data["ok"] != true || data["biz_id"] != "biz-1" {
		t.Fatalf("grant response unexpected: %+v", data)
	}

	rm := newHandlerTestEngine(h, http.MethodPost, "/admin/players/:player_id/mails", h.SendAdminMail)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/players/1001/mails", strings.NewReader(
		`{"biz_id":"biz-m1","title":"补偿","content":"c","gold":10,"diamond":2,"item_id":1,"item_count":3,"expire_at":9999999999}`))
	req.Header.Set("Content-Type", "application/json")
	rm.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("mail status=%d body=%s", w.Code, w.Body.String())
	}
	mr := adm.mailReq
	if mr == nil || mr.GetPlayerId() != 1001 || mr.GetBizId() != "biz-m1" || mr.GetTitle() != "补偿" ||
		mr.GetGold() != 10 || mr.GetDiamond() != 2 || mr.GetItemId() != 1 || mr.GetItemCount() != 3 {
		t.Fatalf("mail request unexpected: %+v", mr)
	}
	if mr.GetAudit().GetRequestId() != "req-test-1" || mr.GetAudit().GetOperator() != "admin_token" {
		t.Fatalf("mail audit meta unexpected: %+v", mr.GetAudit())
	}
	data = decodeData(t, w.Body.Bytes())
	if data["mail_id"] != float64(9001) || data["biz_id"] != "biz-m1" {
		t.Fatalf("mail response unexpected: %+v", data)
	}
}

// TestAdminAccountControlHandlers 验证封禁/解封/踢下线/禁言处理器转发路径玩家与禁言时长。
func TestAdminAccountControlHandlers(t *testing.T) {
	adm := &fakeAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())

	call := func(method, path, body string, handler func(*gin.Context)) *httptest.ResponseRecorder {
		engine := newHandlerTestEngine(h, method, path, handler)
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, strings.Replace(path, ":player_id", "1001", 1), nil)
		} else {
			req = httptest.NewRequest(method, strings.Replace(path, ":player_id", "1001", 1), strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}

	w := call(http.MethodPost, "/admin/players/:player_id/ban", "", h.BanAdminPlayer)
	if w.Code != http.StatusOK || adm.banReq == nil || adm.banReq.GetPlayerId() != 1001 ||
		adm.banReq.GetAudit().GetRequestId() != "req-test-1" {
		t.Fatalf("ban handler unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.banReq)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["changed"] != true {
		t.Fatalf("ban response unexpected: %+v", data)
	}
	state, _ := data["state"].(map[string]any)
	if state == nil || state["status"] != float64(1) || state["session_version"] != float64(2) {
		t.Fatalf("ban state unexpected: %+v", data)
	}

	w = call(http.MethodPost, "/admin/players/:player_id/unban", "", h.UnbanAdminPlayer)
	if w.Code != http.StatusOK || adm.unbanReq == nil || adm.unbanReq.GetPlayerId() != 1001 {
		t.Fatalf("unban handler unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.unbanReq)
	}
	w = call(http.MethodPost, "/admin/players/:player_id/kick", "", h.KickAdminPlayer)
	if w.Code != http.StatusOK || adm.kickReq == nil || adm.kickReq.GetPlayerId() != 1001 {
		t.Fatalf("kick handler unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.kickReq)
	}

	w = call(http.MethodPost, "/admin/players/:player_id/mute", `{"duration_seconds":60}`, h.MuteAdminPlayer)
	if w.Code != http.StatusOK || adm.muteReq == nil || adm.muteReq.GetPlayerId() != 1001 ||
		adm.muteReq.GetDurationSeconds() != 60 {
		t.Fatalf("mute handler unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.muteReq)
	}
	data = decodeData(t, w.Body.Bytes())
	state, _ = data["state"].(map[string]any)
	if state == nil || state["mute_until"] != float64(123456) {
		t.Fatalf("mute state unexpected: %+v", data)
	}
	// 空 body 视为解除禁言（duration_seconds=0）。
	w = call(http.MethodPost, "/admin/players/:player_id/mute", "", h.MuteAdminPlayer)
	if w.Code != http.StatusOK || adm.muteReq.GetDurationSeconds() != 0 {
		t.Fatalf("empty mute body unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.muteReq)
	}

	// 解除登录锁：透传 player_id 与审计元数据，并返回账号用户名与是否实际解锁。
	w = call(http.MethodPost, "/admin/players/:player_id/unlock-login", "", h.UnlockAdminPlayer)
	if w.Code != http.StatusOK || adm.unlockReq == nil || adm.unlockReq.GetPlayerId() != 1001 ||
		adm.unlockReq.GetAudit().GetRequestId() != "req-test-1" {
		t.Fatalf("unlock-login handler unexpected: status=%d body=%s req=%+v", w.Code, w.Body.String(), adm.unlockReq)
	}
	data = decodeData(t, w.Body.Bytes())
	if data["ok"] != true || data["username"] != "alice" || data["was_locked"] != true ||
		data["player_id"] != float64(1001) {
		t.Fatalf("unlock-login response unexpected: %+v", data)
	}

	// 非法玩家 ID 不应调用下游。
	engine := newHandlerTestEngine(h, http.MethodPost, "/admin/players/:player_id/ban", h.BanAdminPlayer)
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/players/0/ban", nil))
	if !strings.Contains(w.Body.String(), `"code":40000`) {
		t.Fatalf("invalid player should fail: body=%s", w.Body.String())
	}
}

// TestAdminAuditLogsHandler 验证审计查询参数透传、响应组装与非法参数处理。
func TestAdminAuditLogsHandler(t *testing.T) {
	adm := &fakeAdminClient{}
	h := New(&client.Clients{Admin: adm}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/admin/audit-logs", h.ListAdminAuditLogs)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/audit-logs?action=grant_reward&target_type=player&target_id=1001&limit=10&before_id=99", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("audit logs status=%d body=%s", w.Code, w.Body.String())
	}
	lr := adm.listReq
	if lr == nil || lr.GetAction() != "grant_reward" || lr.GetTargetType() != "player" ||
		lr.GetTargetId() != 1001 || lr.GetLimit() != 10 || lr.GetBeforeId() != 99 {
		t.Fatalf("audit list request unexpected: %+v", lr)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["has_more"] != true || data["next_before_id"] != float64(10) {
		t.Fatalf("audit list response unexpected: %+v", data)
	}
	entries, _ := data["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("audit entries=%d want 1", len(entries))
	}
	entry := entries[0].(map[string]any)
	if entry["action"] != "grant_reward" || entry["params_json"] != `{"gold":10}` || entry["operator"] != "admin_token" {
		t.Fatalf("audit entry unexpected: %+v", entry)
	}

	for _, query := range []string{"limit=x", "target_id=x", "before_id=x"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/audit-logs?"+query, nil))
		if !strings.Contains(w.Body.String(), `"code":40000`) {
			t.Fatalf("query %s should fail with invalid argument: body=%s", query, w.Body.String())
		}
	}
}

// TestAdminClientMissingReturnsUnavailable 验证未装配 admin 客户端时返回统一服务不可用，而不是 panic。
func TestAdminClientMissingReturnsUnavailable(t *testing.T) {
	h := New(&client.Clients{}, config.RiskConfig{}, nil, zap.NewNop())
	r := newHandlerTestEngine(h, http.MethodGet, "/admin/players/:player_id", h.GetAdminPlayerOverview)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/players/1001", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"code":50000`) {
		t.Fatalf("missing admin client response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestExistingAdminActionsRecordAudit 验证既有管理端写操作在保留原日志的同时上报审计落库，
// 且审计失败不会改变业务接口返回结果。
func TestExistingAdminActionsRecordAudit(t *testing.T) {
	mail := &fakeMailClient{}
	adm := &fakeAdminClient{}
	core, logs := observer.New(zap.InfoLevel)
	h := New(&client.Clients{Mail: mail, Admin: adm}, config.RiskConfig{}, nil, zap.New(core))
	r := newHandlerTestEngine(h, http.MethodPost, "/admin/global-mails", h.CreateGlobalMail)

	body := `{"title":"全服补偿","content":"c","reward_json":"{\"gold\":10}","start_at":100,"expire_at":200,"target_region":"local"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/global-mails", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", "super-secret-admin-token")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":1001`) {
		t.Fatalf("create global mail response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.auditCalls != 1 {
		t.Fatalf("audit calls=%d want 1", adm.auditCalls)
	}
	ar := adm.auditReq
	if ar.GetAction() != "create_global_mail" || ar.GetTargetType() != "global_mail" ||
		ar.GetTargetId() != 1001 || ar.GetResult() != "success" || ar.GetErrorMessage() != "" ||
		ar.GetOperator() != "admin_token" || ar.GetRequestId() != "req-test-1" {
		t.Fatalf("recorded audit request unexpected: %+v", ar)
	}
	if !strings.Contains(ar.GetParamsJson(), "全服补偿") || strings.Contains(ar.GetParamsJson(), "super-secret") {
		t.Fatalf("audit params unexpected: %s", ar.GetParamsJson())
	}
	// 原有结构化日志仍然输出，不破坏既有审计字段兼容性。
	entries := logs.All()
	if len(entries) != 1 || entries[0].ContextMap()["audit_action"] != "create_global_mail" {
		t.Fatalf("legacy audit log unexpected: %+v", entries)
	}

	// 审计服务不可用时业务接口仍成功返回，只记录告警日志。
	adm.auditErr = errors.New("audit service down")
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/global-mails", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":1001`) {
		t.Fatalf("audit failure should not block business: status=%d body=%s", w.Code, w.Body.String())
	}
	if adm.auditCalls != 2 {
		t.Fatalf("audit calls=%d want 2", adm.auditCalls)
	}
}
