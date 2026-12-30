package service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/pkg/config"
)

// makeFriends 通过申请-接受流程建立双向好友关系。
func makeFriends(t *testing.T, d *testDeps, a, b int64) {
	t.Helper()
	ctx := context.Background()
	req, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: a, TargetPlayerId: b})
	if err != nil {
		t.Fatalf("send friend request: %v", err)
	}
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: b, RequestId: req.GetId(), Accept: true,
	}); err != nil {
		t.Fatalf("accept friend request: %v", err)
	}
}

// TestFriendRequestLifecycleAndAutoAccept 覆盖申请幂等、方向列表、越权响应、自动接受、拉黑解除与好友删除。
func TestFriendRequestLifecycleAndAutoAccept(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)

	// 参数边界
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1001}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("self request want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 0, TargetPlayerId: 1002}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing player want InvalidArgument, got %v", err)
	}
	// 目标账号不存在
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 9999}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing target want NotFound, got %v", err)
	}
	// 敏感词消息被拒绝
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1002, Message: "加我外挂"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("sensitive message want InvalidArgument, got %v", err)
	}

	req, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1002, Message: "一起玩"})
	if err != nil || req.GetStatus() != friendReqPending || req.GetFromPlayerId() != 1001 || req.GetToPlayerId() != 1002 {
		t.Fatalf("send request unexpected: %+v err=%v", req, err)
	}
	// 重复发送幂等返回同一条申请，不重复占用配额。
	dup, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1002})
	if err != nil || dup.GetId() != req.GetId() {
		t.Fatalf("duplicate send unexpected: %+v err=%v", dup, err)
	}

	inbox, err := d.svc.ListFriendRequests(ctx, &socialv1.ListFriendRequestsRequest{PlayerId: 1002})
	if err != nil || len(inbox.GetRequests()) != 1 || inbox.GetRequests()[0].GetId() != req.GetId() {
		t.Fatalf("inbox unexpected: %+v err=%v", inbox, err)
	}
	outbox, err := d.svc.ListFriendRequests(ctx, &socialv1.ListFriendRequestsRequest{PlayerId: 1001, Direction: "outbox"})
	if err != nil || len(outbox.GetRequests()) != 1 {
		t.Fatalf("outbox unexpected: %+v err=%v", outbox, err)
	}
	if _, err := d.svc.ListFriendRequests(ctx, &socialv1.ListFriendRequestsRequest{PlayerId: 1001, Direction: "bad"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad direction want InvalidArgument, got %v", err)
	}

	// 非被申请人不能处理
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: 1003, RequestId: req.GetId(), Accept: true,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("respond by other want PermissionDenied, got %v", err)
	}
	accepted, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: 1002, RequestId: req.GetId(), Accept: true,
	})
	if err != nil || accepted.GetStatus() != friendReqApproved {
		t.Fatalf("accept unexpected: %+v err=%v", accepted, err)
	}
	// 重复接受幂等；拒绝已同意申请报错
	if again, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: 1002, RequestId: req.GetId(), Accept: true,
	}); err != nil || again.GetStatus() != friendReqApproved {
		t.Fatalf("repeat accept unexpected: %+v err=%v", again, err)
	}
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: 1002, RequestId: req.GetId(), Accept: false,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("reject accepted want FailedPrecondition, got %v", err)
	}
	// 已是好友不能再发申请
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1002}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("already friend want AlreadyExists, got %v", err)
	}

	friends, err := d.svc.ListFriends(ctx, &socialv1.ListFriendsRequest{PlayerId: 1001})
	if err != nil || len(friends.GetFriends()) != 1 || friends.GetFriends()[0].GetPlayerId() != 1002 ||
		friends.GetFriends()[0].GetNickname() != "玩家1002" || friends.GetFriends()[0].GetLevel() != 10 {
		t.Fatalf("friends unexpected: %+v err=%v", friends, err)
	}

	// 反向申请自动通过，避免双方互相等待。
	r23, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1002, TargetPlayerId: 1003})
	if err != nil {
		t.Fatalf("send 1002->1003: %v", err)
	}
	auto, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1003, TargetPlayerId: 1002})
	if err != nil || auto.GetStatus() != friendReqApproved || auto.GetId() != r23.GetId() {
		t.Fatalf("auto accept unexpected: %+v err=%v", auto, err)
	}
	if ok, err := d.repo.AreFriends(ctx, 1002, 1003); err != nil || !ok {
		t.Fatalf("auto accepted not friends: ok=%v err=%v", ok, err)
	}

	// 拉黑自动解除双向好友，并阻止后续申请/赠礼。
	if _, err := d.svc.BlockPlayer(ctx, &socialv1.BlockPlayerRequest{PlayerId: 1001, TargetPlayerId: 1002, Reason: "骚扰"}); err != nil {
		t.Fatalf("block: %v", err)
	}
	if ok, _ := d.repo.AreFriends(ctx, 1001, 1002); ok {
		t.Fatalf("block should remove friendship")
	}
	if _, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1002, TargetPlayerId: 1001}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("blocked send want FailedPrecondition, got %v", err)
	}
	bl, err := d.svc.ListBlacklist(ctx, &socialv1.ListBlacklistRequest{PlayerId: 1001})
	if err != nil || len(bl.GetEntries()) != 1 || bl.GetEntries()[0].GetBlockedPlayerId() != 1002 || bl.GetEntries()[0].GetReason() != "骚扰" {
		t.Fatalf("blacklist unexpected: %+v err=%v", bl, err)
	}
	// 拉黑自己拒绝
	if _, err := d.svc.BlockPlayer(ctx, &socialv1.BlockPlayerRequest{PlayerId: 1001, TargetPlayerId: 1001}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("block self want InvalidArgument, got %v", err)
	}
	// 解除拉黑幂等
	for i := 0; i < 2; i++ {
		if _, err := d.svc.UnblockPlayer(ctx, &socialv1.UnblockPlayerRequest{PlayerId: 1001, TargetPlayerId: 1002}); err != nil {
			t.Fatalf("unblock #%d: %v", i, err)
		}
	}
	if bl, _ := d.svc.ListBlacklist(ctx, &socialv1.ListBlacklistRequest{PlayerId: 1001}); len(bl.GetEntries()) != 0 {
		t.Fatalf("blacklist should be empty after unblock: %+v", bl)
	}
	// 删除好友幂等（即使已不存在也成功）
	for i := 0; i < 2; i++ {
		if resp, err := d.svc.DeleteFriend(ctx, &socialv1.DeleteFriendRequest{PlayerId: 1002, FriendId: 1003}); err != nil || !resp.GetOk() {
			t.Fatalf("delete friend #%d: reply=%+v err=%v", i, resp, err)
		}
	}
	// 被拒绝的申请可重新发起重置为 pending
	r4, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1002})
	if err != nil {
		t.Fatalf("resend after block removed: %v", err)
	}
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{PlayerId: 1002, RequestId: r4.GetId(), Accept: false}); err != nil {
		t.Fatalf("reject new request: %v", err)
	}
	if rejected, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{PlayerId: 1002, RequestId: r4.GetId(), Accept: false}); err != nil || rejected.GetStatus() != friendReqRejected {
		t.Fatalf("repeat reject unexpected: %+v err=%v", rejected, err)
	}
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{PlayerId: 1002, RequestId: r4.GetId(), Accept: true}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("rejected cannot accept want FailedPrecondition, got %v", err)
	}
}

// TestFriendCapacityLimit 验证双方好友数量上限在同意申请时生效。
func TestFriendCapacityLimit(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{FriendMaxCount: 1})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)
	makeFriends(t, d, 1001, 1002)
	req, err := d.svc.SendFriendRequest(ctx, &socialv1.SendFriendRequestRequest{PlayerId: 1001, TargetPlayerId: 1003})
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
	if _, err := d.svc.RespondFriendRequest(ctx, &socialv1.RespondFriendRequestRequest{
		PlayerId: 1003, RequestId: req.GetId(), Accept: true,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("accept over capacity want FailedPrecondition, got %v", err)
	}
}

// TestStaminaGiftSendClaimIdempotent 验证体力赠礼幂等占位、领取幂等入账、失败重试与余额校验。
func TestStaminaGiftSendClaimIdempotent(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)
	makeFriends(t, d, 1001, 1002)

	// 非好友不能赠礼
	if _, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1001, FriendId: 1003}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("non friend gift want FailedPrecondition, got %v", err)
	}
	gift, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1001, FriendId: 1002})
	if err != nil || gift.GetStatus() != friendGiftPending || gift.GetAmount() != 5 ||
		gift.GetBizId() != "friend-gift:1001:1002:20261229" || gift.GetGiftDate() != "20261229" {
		t.Fatalf("send gift unexpected: %+v err=%v", gift, err)
	}
	// 同一天重复赠送幂等返回原记录
	dup, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1001, FriendId: 1002})
	if err != nil || dup.GetId() != gift.GetId() || dup.GetBizId() != gift.GetBizId() {
		t.Fatalf("duplicate gift unexpected: %+v err=%v", dup, err)
	}
	// 接收列表可见
	recv, err := d.svc.ListStaminaGifts(ctx, &socialv1.ListStaminaGiftsRequest{PlayerId: 1002, Received: true})
	if err != nil || len(recv.GetGifts()) != 1 || recv.GetGifts()[0].GetFromPlayerId() != 1001 {
		t.Fatalf("received gifts unexpected: %+v err=%v", recv, err)
	}

	// 领取通过 wallet.Credit(stamina, biz_type=friend_gift, biz_id=...) 幂等入账
	claim, err := d.svc.ClaimStaminaGifts(ctx, &socialv1.ClaimStaminaGiftsRequest{PlayerId: 1002})
	if err != nil || claim.GetClaimed() != 1 || claim.GetAmount() != 5 || claim.GetStaminaBalance() != 5 {
		t.Fatalf("claim unexpected: %+v err=%v", claim, err)
	}
	if len(d.wallet.credits) != 1 {
		t.Fatalf("wallet credit calls = %d, want 1", len(d.wallet.credits))
	}
	cred := d.wallet.credits[0]
	if cred.GetPlayerId() != 1002 || cred.GetAmount() != 5 || cred.GetCurrency() != "stamina" ||
		cred.GetBizType() != "friend_gift" || cred.GetBizId() != gift.GetBizId() {
		t.Fatalf("wallet credit request unexpected: %+v", cred)
	}
	// 重复领取不再入账
	claim2, err := d.svc.ClaimStaminaGifts(ctx, &socialv1.ClaimStaminaGiftsRequest{PlayerId: 1002})
	if err != nil || claim2.GetClaimed() != 0 || claim2.GetAmount() != 0 || claim2.GetStaminaBalance() != 5 {
		t.Fatalf("repeat claim unexpected: %+v err=%v", claim2, err)
	}
	// 即使状态被重置回 pending，相同 biz_id 也不会二次加体力。
	if err := d.repo.UpdateFriendGiftStatus(ctx, gift.GetId(), friendGiftPending); err != nil {
		t.Fatalf("reset gift status: %v", err)
	}
	claim3, err := d.svc.ClaimStaminaGifts(ctx, &socialv1.ClaimStaminaGiftsRequest{PlayerId: 1002})
	if err != nil || d.wallet.balance(1002, "stamina") != 5 || claim3.GetStaminaBalance() != 5 {
		t.Fatalf("biz id idempotency failed: reply=%+v balance=%d err=%v", claim3, d.wallet.balance(1002, "stamina"), err)
	}

	// 反向赠礼：钱包失败时返回 Unavailable 并标记 failed，重试后成功入账。
	giftBack, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1002, FriendId: 1001})
	if err != nil {
		t.Fatalf("send back gift: %v", err)
	}
	d.wallet.creditErr = status.Error(codes.Unavailable, "wallet down")
	if _, err := d.svc.ClaimStaminaGifts(ctx, &socialv1.ClaimStaminaGiftsRequest{PlayerId: 1001}); status.Code(err) != codes.Unavailable {
		t.Fatalf("claim with wallet down want Unavailable, got %v", err)
	}
	stored, err := d.repo.GetFriendGift(ctx, giftBack.GetId())
	if err != nil || stored == nil || stored.Status != friendGiftFailed {
		t.Fatalf("gift should be marked failed: %+v err=%v", stored, err)
	}
	d.wallet.creditErr = nil
	retry, err := d.svc.ClaimStaminaGifts(ctx, &socialv1.ClaimStaminaGiftsRequest{PlayerId: 1001})
	if err != nil || retry.GetClaimed() != 1 || retry.GetAmount() != 5 || retry.GetStaminaBalance() != 5 {
		t.Fatalf("retry claim unexpected: %+v err=%v", retry, err)
	}

	// 拉黑关系阻止赠礼并报错
	if _, err := d.svc.BlockPlayer(ctx, &socialv1.BlockPlayerRequest{PlayerId: 1002, TargetPlayerId: 1001}); err != nil {
		t.Fatalf("block: %v", err)
	}
	if _, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1002, FriendId: 1001}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("blocked gift want FailedPrecondition, got %v", err)
	}
}

// TestStaminaGiftDailyLimits 验证发送方每日赠礼上限与接收方每日接收上限。
func TestStaminaGiftDailyLimits(t *testing.T) {
	d := newTestDepsWithConfig(t, config.SocialConfig{
		FriendGiftDailySendLimit:    1,
		FriendGiftDailyReceiveLimit: 1,
	})
	ctx := context.Background()
	d.seedPlayer(1001, 1002, 1003)
	makeFriends(t, d, 1001, 1002)
	makeFriends(t, d, 1001, 1003)

	if _, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1001, FriendId: 1002}); err != nil {
		t.Fatalf("first gift: %v", err)
	}
	// 发送方超过每日上限
	if _, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1001, FriendId: 1003}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("sender over limit want ResourceExhausted, got %v", err)
	}
	// 另一发送方向 1002 赠礼，接收方超过每日上限
	makeFriends(t, d, 1003, 1002)
	if _, err := d.svc.SendStaminaGift(ctx, &socialv1.SendStaminaGiftRequest{PlayerId: 1003, FriendId: 1002}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("receiver over limit want ResourceExhausted, got %v", err)
	}
}

// TestSocialListDegradeOnDBError 验证非核心读链路在数据库异常时降级返回空列表而不阻塞主链路。
func TestSocialListDegradeOnDBError(t *testing.T) {
	d := newTestDeps(t)
	ctx := context.Background()
	sqlDB, err := d.db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if reply, err := d.svc.ListFriends(ctx, &socialv1.ListFriendsRequest{PlayerId: 1001}); err != nil || len(reply.GetFriends()) != 0 {
		t.Fatalf("friends should degrade to empty: reply=%+v err=%v", reply, err)
	}
	if reply, err := d.svc.ListFriendRequests(ctx, &socialv1.ListFriendRequestsRequest{PlayerId: 1001}); err != nil || len(reply.GetRequests()) != 0 {
		t.Fatalf("requests should degrade to empty: reply=%+v err=%v", reply, err)
	}
	if reply, err := d.svc.ListBlacklist(ctx, &socialv1.ListBlacklistRequest{PlayerId: 1001}); err != nil || len(reply.GetEntries()) != 0 {
		t.Fatalf("blacklist should degrade to empty: reply=%+v err=%v", reply, err)
	}
	if reply, err := d.svc.ListStaminaGifts(ctx, &socialv1.ListStaminaGiftsRequest{PlayerId: 1001}); err != nil || len(reply.GetGifts()) != 0 {
		t.Fatalf("gifts should degrade to empty: reply=%+v err=%v", reply, err)
	}
}
