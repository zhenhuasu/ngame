package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/gateway/client"
	"ngame/pkg/config"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// fakeSocialClient 记录网关转发给 social 服务的请求并返回预设响应/错误。
type fakeSocialClient struct {
	socialv1.SocialClient
	last    any
	err     error
	friends *socialv1.ListFriendsReply
	bosses  *socialv1.ListBossesReply
}

func (f *fakeSocialClient) SendFriendRequest(_ context.Context, req *socialv1.SendFriendRequestRequest, _ ...grpc.CallOption) (*socialv1.FriendRequestInfo, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.FriendRequestInfo{Id: 9001, Status: "pending"}, nil
}

func (f *fakeSocialClient) ListFriends(_ context.Context, req *socialv1.ListFriendsRequest, _ ...grpc.CallOption) (*socialv1.ListFriendsReply, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	if f.friends != nil {
		return f.friends, nil
	}
	return &socialv1.ListFriendsReply{Friends: []*socialv1.FriendInfo{{PlayerId: 1002, Nickname: "好友", Level: 12, CreatedAt: 1700000000}}}, nil
}

func (f *fakeSocialClient) ListChatMessages(_ context.Context, req *socialv1.ListChatMessagesRequest, _ ...grpc.CallOption) (*socialv1.ListChatMessagesReply, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.ListChatMessagesReply{Messages: []*socialv1.ChatMessageInfo{{Id: 55, Channel: "world", Content: "hi"}}}, nil
}

func (f *fakeSocialClient) StartBossChallenge(_ context.Context, req *socialv1.StartBossChallengeRequest, _ ...grpc.CallOption) (*socialv1.StartBossChallengeReply, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.StartBossChallengeReply{BattleId: "b-1", Seed: 18446744073709551615, BossId: req.GetBossId(), ChallengeId: "c-1"}, nil
}

func (f *fakeSocialClient) AdminCreateBoss(_ context.Context, req *socialv1.AdminCreateBossRequest, _ ...grpc.CallOption) (*socialv1.BossInfo, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.BossInfo{BossId: "boss-new", MaxHp: req.GetMaxHp(), Hp: req.GetMaxHp(), Status: "active"}, nil
}

func (f *fakeSocialClient) AdminSettleBoss(_ context.Context, req *socialv1.AdminSettleBossRequest, _ ...grpc.CallOption) (*socialv1.BossSettleReply, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.BossSettleReply{Ok: true, Duplicate: true, BossId: req.GetBossId(), Status: "settled"}, nil
}

func (f *fakeSocialClient) AdminDeleteChatMessage(_ context.Context, req *socialv1.AdminDeleteChatMessageRequest, _ ...grpc.CallOption) (*socialv1.ChatMessageInfo, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.ChatMessageInfo{Id: req.GetMessageId(), Status: "deleted"}, nil
}

func (f *fakeSocialClient) AdminResolveChatReport(_ context.Context, req *socialv1.AdminResolveChatReportRequest, _ ...grpc.CallOption) (*socialv1.ChatReportInfo, error) {
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	return &socialv1.ChatReportInfo{Id: req.GetReportId(), Status: "deleted", Handler: req.GetOperator()}, nil
}

// socialTestEngine 构造带玩家身份上下文的最小引擎，便于验证参数绑定与转发。
func socialTestEngine(h *Handlers, method, path string, handler gin.HandlerFunc) *gin.Engine {
	return newHandlerTestEngine(h, method, path, handler)
}

// socialAdminTestEngine 构造带管理员会话身份与请求 ID 的引擎，验证审计身份透传。
func socialAdminTestEngine(h *Handlers, method, path string, handler gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(httpx.ContextAdminID, int64(7001))
		c.Set(httpx.ContextAdminUsername, "admin1")
		c.Set(httpx.ContextRequestID, "req-admin-1")
		c.Next()
	})
	r.Handle(method, path, handler)
	return r
}

// doSocialJSON 发送 JSON 请求并返回响应记录器。
func doSocialJSON(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestSocialProtoToMapInt64Numbers 验证统一 proto 序列化把 64 位整数编码为 JSON 数字并保持精度。
func TestSocialProtoToMapInt64Numbers(t *testing.T) {
	reply := &socialv1.StartBossChallengeReply{
		BattleId: "b-1", Seed: 18446744073709551615, BossId: "boss-1", ChallengeId: "c-1",
	}
	m, err := httpx.ProtoToMap(reply)
	if err != nil {
		t.Fatalf("proto to map: %v", err)
	}
	if _, ok := m["seed"].(json.Number); !ok {
		t.Fatalf("seed should be json.Number, got %T %v", m["seed"], m["seed"])
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal map: %v", err)
	}
	if !strings.Contains(string(raw), `"seed":18446744073709551615`) {
		t.Fatalf("uint64 precision lost: %s", string(raw))
	}

	list, err := httpx.ProtoToMap(&socialv1.ListFriendsReply{Friends: []*socialv1.FriendInfo{{PlayerId: 1002, Level: 3}}})
	if err != nil {
		t.Fatalf("proto to map: %v", err)
	}
	friends, _ := list["friends"].([]any)
	if len(friends) != 1 {
		t.Fatalf("friends unexpected: %+v", list)
	}
	f0, _ := friends[0].(map[string]any)
	if _, ok := f0["player_id"].(json.Number); !ok {
		t.Fatalf("nested int64 should be json.Number: %#v", f0["player_id"])
	}
	if _, ok := f0["level"].(float64); !ok {
		t.Fatalf("int32 should remain JSON number: %#v", f0["level"])
	}
	// 空列表按 proto 字段名输出为 [] 而非 null
	empty, err := httpx.ProtoToMap(&socialv1.ListFriendsReply{})
	if err != nil {
		t.Fatalf("proto to map: %v", err)
	}
	if items, ok := empty["friends"].([]any); !ok || len(items) != 0 {
		t.Fatalf("empty list should serialize as []: %+v", empty)
	}
}

// TestSocialFriendAndChatHandlers 验证好友/聊天处理器参数绑定、校验错误与响应数字类型。
func TestSocialFriendAndChatHandlers(t *testing.T) {
	fake := &fakeSocialClient{}
	h := New(&client.Clients{Social: fake}, config.RiskConfig{}, nil, zap.NewNop())

	// 申请好友：透传登录玩家 ID
	r := socialTestEngine(h, http.MethodPost, "/friends/requests", h.SendFriendRequest)
	w := doSocialJSON(r, http.MethodPost, "/friends/requests", `{"target_player_id":1002,"message":"一起玩"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("send friend status=%d body=%s", w.Code, w.Body.String())
	}
	req := fake.last.(*socialv1.SendFriendRequestRequest)
	if req.GetPlayerId() != 42 || req.GetTargetPlayerId() != 1002 || req.GetMessage() != "一起玩" {
		t.Fatalf("send friend request forwarded unexpected: %+v", req)
	}
	data := decodeData(t, w.Body.Bytes())
	if data["id"] != float64(9001) || !strings.Contains(w.Body.String(), `"id":9001`) {
		t.Fatalf("send friend response id should be number: %s", w.Body.String())
	}
	// 缺必填字段
	w = doSocialJSON(r, http.MethodPost, "/friends/requests", `{}`)
	if code := responseCode(t, w.Body.Bytes()); code != errcode.InvalidArgument {
		t.Fatalf("missing target code=%d want %d", code, errcode.InvalidArgument)
	}

	// 好友列表：列表接口将 64 位 ID 输出为数字而非字符串
	r = socialTestEngine(h, http.MethodGet, "/friends", h.ListFriends)
	w = doSocialJSON(r, http.MethodGet, "/friends?limit=5", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"player_id":1002`) || !strings.Contains(w.Body.String(), `"created_at":1700000000`) {
		t.Fatalf("list friends response unexpected: status=%d body=%s", w.Code, w.Body.String())
	}
	listReq := fake.last.(*socialv1.ListFriendsRequest)
	if listReq.GetPlayerId() != 42 || listReq.GetLimit() != 5 {
		t.Fatalf("list friends request unexpected: %+v", listReq)
	}
	// 非法 limit
	w = doSocialJSON(r, http.MethodGet, "/friends?limit=abc", "")
	if code := responseCode(t, w.Body.Bytes()); code != errcode.InvalidArgument {
		t.Fatalf("bad limit code=%d", code)
	}

	// 聊天短轮询：since_id/guild_id/limit/channel 透传
	r = socialTestEngine(h, http.MethodGet, "/chat/messages", h.ListChatMessages)
	w = doSocialJSON(r, http.MethodGet, "/chat/messages?channel=guild&guild_id=88&since_id=10&limit=20", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list chat status=%d body=%s", w.Code, w.Body.String())
	}
	chatReq := fake.last.(*socialv1.ListChatMessagesRequest)
	if chatReq.GetPlayerId() != 42 || chatReq.GetChannel() != "guild" || chatReq.GetGuildId() != 88 || chatReq.GetSinceId() != 10 || chatReq.GetLimit() != 20 {
		t.Fatalf("chat list request unexpected: %+v", chatReq)
	}
	for _, qs := range []string{"since_id=-1", "since_id=abc", "guild_id=-2", "limit=bad"} {
		w = doSocialJSON(r, http.MethodGet, "/chat/messages?"+qs, "")
		if code := responseCode(t, w.Body.Bytes()); code != errcode.InvalidArgument {
			t.Fatalf("query %s code=%d want InvalidArgument", qs, code)
		}
	}

	// 开始 Boss 挑战：路径参数转发且 uint64 seed 输出为数字
	r = socialTestEngine(h, http.MethodPost, "/bosses/:boss_id/challenge", h.StartBossChallenge)
	w = doSocialJSON(r, http.MethodPost, "/bosses/boss-1/challenge", "")
	if !strings.Contains(w.Body.String(), `"seed":18446744073709551615`) {
		t.Fatalf("boss challenge seed type unexpected: %s", w.Body.String())
	}
	bossReq := fake.last.(*socialv1.StartBossChallengeRequest)
	if bossReq.GetPlayerId() != 42 || bossReq.GetBossId() != "boss-1" {
		t.Fatalf("boss challenge request unexpected: %+v", bossReq)
	}

	// 下行错误映射：PermissionDenied -> 40300，Unavailable -> 50000
	fake.err = status.Error(codes.PermissionDenied, "feature denied")
	w = doSocialJSON(r, http.MethodPost, "/bosses/boss-1/challenge", "")
	if code := responseCode(t, w.Body.Bytes()); code != errcode.Forbidden {
		t.Fatalf("permission denied code=%d want %d", code, errcode.Forbidden)
	}
	fake.err = status.Error(codes.Unavailable, "down")
	w = doSocialJSON(r, http.MethodPost, "/bosses/boss-1/challenge", "")
	if code := responseCode(t, w.Body.Bytes()); code != errcode.Internal {
		t.Fatalf("unavailable code=%d want %d", code, errcode.Internal)
	}
	fake.err = nil

	// 未装配 social 客户端时返回统一错误，不 panic
	noSocial := New(&client.Clients{}, config.RiskConfig{}, nil, zap.NewNop())
	r = socialTestEngine(noSocial, http.MethodGet, "/friends", noSocial.ListFriends)
	w = doSocialJSON(r, http.MethodGet, "/friends", "")
	if code := responseCode(t, w.Body.Bytes()); code != errcode.Internal {
		t.Fatalf("nil social client code=%d want %d", code, errcode.Internal)
	}
}

// TestSocialAdminHandlersPassOperator 验证管理端社交写操作透传真实管理员身份与请求 ID，并支持请求体覆盖 request_id。
func TestSocialAdminHandlersPassOperator(t *testing.T) {
	fake := &fakeSocialClient{}
	h := New(&client.Clients{Social: fake}, config.RiskConfig{}, nil, zap.NewNop())

	// 创建 Boss：忽略客户端伪造的 operator 字段，使用认证上下文身份
	r := socialAdminTestEngine(h, http.MethodPost, "/admin/social/bosses", h.AdminCreateBoss)
	w := doSocialJSON(r, http.MethodPost, "/admin/social/bosses",
		`{"scope":"world","name":"世界Boss","level":1,"max_hp":100,"stage_id":1,"damage_base":10,"start_at":1,"end_at":2,"operator_id":999,"operator":"spoof","request_id":"spoof-req"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin create boss status=%d body=%s", w.Code, w.Body.String())
	}
	createReq := fake.last.(*socialv1.AdminCreateBossRequest)
	if createReq.GetOperatorId() != 7001 || createReq.GetOperator() != "admin1" || createReq.GetRequestId() != "req-admin-1" {
		t.Fatalf("admin create boss identity not from context: %+v", createReq)
	}

	// 结算 Boss：请求体显式 request_id 覆盖上下文值
	r = socialAdminTestEngine(h, http.MethodPost, "/admin/social/bosses/:boss_id/settle", h.AdminSettleBoss)
	w = doSocialJSON(r, http.MethodPost, "/admin/social/bosses/boss-1/settle", `{"reason":"超时","request_id":"settle-req-2"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin settle status=%d body=%s", w.Code, w.Body.String())
	}
	settleReq := fake.last.(*socialv1.AdminSettleBossRequest)
	if settleReq.GetBossId() != "boss-1" || settleReq.GetOperatorId() != 7001 || settleReq.GetOperator() != "admin1" ||
		settleReq.GetReason() != "超时" || settleReq.GetRequestId() != "settle-req-2" {
		t.Fatalf("admin settle request unexpected: %+v", settleReq)
	}

	// 删除聊天消息：缺 reason 校验拒绝，通过后转发路径 ID 与操作人
	r = socialAdminTestEngine(h, http.MethodDelete, "/admin/social/chat/messages/:message_id", h.AdminDeleteChatMessage)
	w = doSocialJSON(r, http.MethodDelete, "/admin/social/chat/messages/55", `{}`)
	if code := responseCode(t, w.Body.Bytes()); code != errcode.InvalidArgument {
		t.Fatalf("delete without reason code=%d want InvalidArgument", code)
	}
	w = doSocialJSON(r, http.MethodDelete, "/admin/social/chat/messages/55", `{"reason":"违规"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin delete status=%d body=%s", w.Code, w.Body.String())
	}
	delReq := fake.last.(*socialv1.AdminDeleteChatMessageRequest)
	if delReq.GetMessageId() != 55 || delReq.GetReason() != "违规" || delReq.GetOperatorId() != 7001 ||
		delReq.GetOperator() != "admin1" || delReq.GetRequestId() != "req-admin-1" {
		t.Fatalf("admin delete request unexpected: %+v", delReq)
	}

	// 处理举报：action 必填
	r = socialAdminTestEngine(h, http.MethodPost, "/admin/social/chat/reports/:report_id/resolve", h.AdminResolveChatReport)
	w = doSocialJSON(r, http.MethodPost, "/admin/social/chat/reports/77/resolve", `{}`)
	if code := responseCode(t, w.Body.Bytes()); code != errcode.InvalidArgument {
		t.Fatalf("resolve without action code=%d want InvalidArgument", code)
	}
	w = doSocialJSON(r, http.MethodPost, "/admin/social/chat/reports/77/resolve", `{"action":"delete","remark":"确认违规"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin resolve status=%d body=%s", w.Code, w.Body.String())
	}
	resolveReq := fake.last.(*socialv1.AdminResolveChatReportRequest)
	if resolveReq.GetReportId() != 77 || resolveReq.GetAction() != "delete" || resolveReq.GetRemark() != "确认违规" ||
		resolveReq.GetOperatorId() != 7001 || resolveReq.GetOperator() != "admin1" || resolveReq.GetRequestId() != "req-admin-1" {
		t.Fatalf("admin resolve request unexpected: %+v", resolveReq)
	}
}

// responseCode 解析统一响应体中的业务码。
func responseCode(t *testing.T, body []byte) int {
	t.Helper()
	var resp struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response: %v body=%s", err, string(body))
	}
	return resp.Code
}
