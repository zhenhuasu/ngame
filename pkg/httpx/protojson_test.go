package httpx

import (
	"encoding/json"
	"reflect"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	socialv1 "ngame/api/gen/go/social/v1"
)

// legacyProtoToMap 保留旧实现作为兼容性测试 oracle，验证新编码路径输出完全一致。
func legacyProtoToMap(t *testing.T, msg proto.Message) map[string]any {
	t.Helper()
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(msg)
	if err != nil {
		t.Fatalf("legacy marshal: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("legacy unmarshal: %v", err)
	}
	normalizeProtoJSON(msg.ProtoReflect(), decoded)
	out, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("legacy decoded unexpected: %T", decoded)
	}
	return out
}

// TestProtoToMapMatchesLegacy 验证新 descriptor 编码与旧 protojson 路径在字段/类型/空值上完全一致。
func TestProtoToMapMatchesLegacy(t *testing.T) {
	cases := []struct {
		name string
		msg  proto.Message
	}{
		{
			name: "social nested list and int64",
			msg: &socialv1.ListFriendsReply{Friends: []*socialv1.FriendInfo{
				{PlayerId: 1002, Nickname: "alice", Level: 3, CreatedAt: 1700000000},
			}},
		},
		{
			name: "social empty list and uint64",
			msg:  &socialv1.StartBossChallengeReply{BattleId: "b-1", Seed: ^uint64(0)},
		},
		{
			name: "social map int32 key and value",
			msg:  &socialv1.ResolveAssistReply{OwnerPlayerId: 99, TowerLevels: map[int32]int32{2: 3}},
		},
		{
			name: "social empty map",
			msg:  &socialv1.ResolveAssistReply{},
		},
		{
			name: "rank nested message and enum",
			msg: &rankv1.GetSeasonRankReply{
				Season:  &rankv1.SeasonInfo{SeasonId: 1, StartAt: 100, EndAt: 200, Modes: []string{"rank"}},
				Entries: []*rankv1.RankEntry{{PlayerId: 2, Score: 10, Rank: 1}},
			},
		},
		{
			name: "rank unset nested message is null",
			msg:  &rankv1.GetSeasonRankReply{},
		},
		{
			name: "rank request with enum",
			msg:  &rankv1.GetSeasonRankRequest{PlayerId: 42, Board: rankv1.RankBoard_RANK_BOARD_STAGE},
		},
		{
			name: "arena rank reply",
			msg: &arenav1.GetRankReply{
				SeasonId: 7, SelfRank: 2, SelfRating: 1020,
				Entries: []*arenav1.RankEntry{{PlayerId: 1001, Rating: 1020, Rank: 1}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProtoToMap(tc.msg)
			if err != nil {
				t.Fatalf("ProtoToMap: %v", err)
			}
			want := legacyProtoToMap(t, tc.msg)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("mismatch\ngot:  %#v\nwant: %#v", got, want)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal got: %v", err)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("json mismatch\ngot:  %s\nwant: %s", gotJSON, wantJSON)
			}
		})
	}
}

// BenchmarkProtoToMap 对比 descriptor 直接编码（fast）与旧 protojson 往返路径（legacy）
// 在典型 social/arena/admin 网关响应上的 ns/op 与 allocs/op，作为 PERF-1 的性能基线。
func BenchmarkProtoToMap(b *testing.B) {
	cases := []struct {
		name string
		msg  proto.Message
	}{
		{name: "social", msg: benchmarkSocialReply()},
		{name: "arena", msg: benchmarkArenaReply()},
		{name: "admin", msg: benchmarkAdminReply()},
	}
	for _, tc := range cases {
		b.Run(tc.name+"/fast", func(b *testing.B) {
			// 预热 descriptor 计划缓存，避免把首次构建计入基准。
			if _, err := ProtoToMap(tc.msg); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ProtoToMap(tc.msg); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = legacyProtoMessageAny(tc.msg.ProtoReflect())
			}
		})
	}
}

// benchmarkSocialReply 构造带 64 位整数与 map 的社交助战响应。
func benchmarkSocialReply() *socialv1.ResolveAssistReply {
	return &socialv1.ResolveAssistReply{
		Allowed: true, Reason: "ok", OwnerPlayerId: 9223372036854775807, Source: "friend",
		TowerLevels: map[int32]int32{1: 3, 2: 5, 3: 7},
	}
}

// benchmarkArenaReply 构造带赛季/积分嵌套消息与防守塔列表的竞技场状态响应。
func benchmarkArenaReply() *arenav1.GetStatusReply {
	return &arenav1.GetStatusReply{
		Season: &arenav1.ArenaSeason{
			SeasonId: 20260101, Name: "S1", StartAt: 1700000000, EndAt: 1702592000,
			Status: "active", StageId: 10, DailyChallenges: 10, WinPoints: 20, LosePoints: -10,
			DefenseWinPoints: 5, DefenseDailyCap: 50, TopN: 100,
		},
		Rating: &arenav1.RatingInfo{
			PlayerId: 100000000001, SeasonId: 20260101, Rating: 1020,
			Wins: 12, Losses: 3, DefenseWins: 4, DefenseLosses: 2, Rank: 15,
		},
		ChallengesUsed: 3, ChallengesLeft: 7,
		Defense: &arenav1.ArenaDefense{
			PlayerId: 100000000001, SeasonId: 20260101, Version: 3, StageId: 10,
			Towers: []*arenav1.DefenseTower{
				{SlotId: 1, TowerId: 101, Level: 5},
				{SlotId: 2, TowerId: 102, Level: 4},
				{SlotId: 3, TowerId: 103, Level: 3},
			},
			SkillIds: []int32{1, 2, 3}, UpdatedAt: 1700000000,
		},
	}
}

// benchmarkAdminReply 构造带多组列表与大量 64 位整数的 GM 玩家总览响应。
func benchmarkAdminReply() *adminv1.PlayerOverviewReply {
	reply := &adminv1.PlayerOverviewReply{
		PlayerId: 100000000001,
		Account: &adminv1.AccountState{
			PlayerId: 100000000001, Status: 1, SessionVersion: 7, MuteUntil: 0, Exists: true,
		},
		Profile: &adminv1.PlayerProfileInfo{
			PlayerId: 100000000001, Nickname: "alice", Avatar: "avatar/1.png",
			Level: 12, Exp: 3400, Gold: 125000, Diamond: 500,
			CreatedAt: 1700000000, UpdatedAt: 1700000100,
		},
		GoldBalance: 125000, DiamondBalance: 500,
	}
	for i := int32(1); i <= 10; i++ {
		reply.StageProgress = append(reply.StageProgress, &adminv1.StageProgressInfo{
			StageId: i, Stars: 3, BestTicks: 900 + i, UpdatedAt: 1700000000 + int64(i),
		})
		reply.Items = append(reply.Items, &adminv1.ItemStackInfo{ItemId: i, Count: int64(i * 100)})
		reply.Mails = append(reply.Mails, &adminv1.MailInfo{
			Id: int64(i), Title: "奖励邮件", Gold: 1000, ItemId: i, ItemCount: 2,
			Status: "claimed", CreatedAt: 1700000000 + int64(i),
		})
	}
	reply.RewardClaims = []*adminv1.StageRewardClaimInfo{
		{Id: 1, StageId: 1, ClaimType: "first_clear", BizId: "stage:1:first", CreatedAt: 1700000000},
	}
	reply.Towers = []*adminv1.TowerInfo{{TowerId: 101, Level: 5}, {TowerId: 102, Level: 4}}
	reply.GoldLedger = []*adminv1.LedgerEntry{
		{Id: 1, BizType: "battle", BizId: "battle:1", Amount: 100, BalanceAfter: 125000, CreatedAt: 1700000000},
	}
	reply.DiamondLedger = []*adminv1.LedgerEntry{
		{Id: 1, BizType: "shop", BizId: "shop:1", Amount: -50, BalanceAfter: 500, CreatedAt: 1700000000},
	}
	reply.ShopOrders = []*adminv1.ShopOrderInfo{
		{OrderId: "SO1", BizId: "shop:1", ProductId: "p1", Currency: "diamond", Price: 50, Status: "delivered", CreatedAt: 1700000000},
	}
	reply.PaymentOrders = []*adminv1.PaymentOrderInfo{
		{OrderId: "PO1", ProductId: "p2", Amount: 6, Gold: 600, Status: "delivered", Channel: "mock", PaidAt: 1700000000, CreatedAt: 1700000000},
	}
	reply.RiskEvents = []*adminv1.RiskEventInfo{
		{Id: 1, EventType: "result_mismatch", BattleId: "b-1", Severity: "high", Detail: "mismatch", CreatedAt: 1700000000},
	}
	return reply
}
