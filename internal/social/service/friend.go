package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/model"
	socialstore "ngame/internal/social/store"
	"ngame/pkg/grpcx"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
)

// 好友申请与关系状态常量。
const (
	friendReqPending   = "pending"
	friendReqApproved  = "approved"
	friendReqRejected  = "rejected"
	friendReqCancelled = "cancelled"
	friendGiftPending  = "pending"
	friendGiftGranted  = "granted"
	friendGiftFailed   = "failed"
)

// SendFriendRequest 发送好友申请。
//
// 幂等与边界：
//   - 已互为好友时拒绝重复添加；
//   - 对方已向当前玩家发过待处理申请时，直接通过形成好友（双向申请自动接受）；
//   - 同一方向已有待处理申请时幂等返回原申请，不重复占每日配额；
//   - 存在任一方拉黑记录时直接拒绝；
//   - 每日申请次数受配置上限约束，Redis 做快速拒绝、DB 计数兜底。
func (s *Service) SendFriendRequest(ctx context.Context, req *socialv1.SendFriendRequestRequest) (*socialv1.FriendRequestInfo, error) {
	from, to := req.GetPlayerId(), req.GetTargetPlayerId()
	if from <= 0 || to <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	if from == to {
		return nil, status.Error(codes.InvalidArgument, "cannot add yourself as friend")
	}
	message := strings.TrimSpace(req.GetMessage())
	if len(message) > 255 {
		return nil, status.Error(codes.InvalidArgument, "message too long")
	}
	if _, reason := s.validateMessage(message, "message", 0, 255); reason != "" && message != "" {
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	// 目标账号必须存在且未封禁；account 依赖异常时拒绝写入，避免向无效账号产生垃圾关系。
	muted, err := s.accountStatus(ctx, from)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
			return nil, err
		}
		return nil, status.Error(codes.Unavailable, "account service unavailable")
	}
	_ = muted // 好友申请不受禁言影响，仅需账号存在且未封禁
	if _, err := s.accountStatus(ctx, to); err != nil {
		if st, ok := status.FromError(err); ok && (st.Code() == codes.NotFound || st.Code() == codes.PermissionDenied) {
			return nil, status.Error(codes.NotFound, "target player not found")
		}
		return nil, status.Error(codes.Unavailable, "account service unavailable")
	}
	if s.blockedEither(ctx, from, to) {
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "rejected").Inc()
		return nil, status.Error(codes.FailedPrecondition, "blocked relationship")
	}
	if s.isFriend(ctx, from, to) {
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "duplicate").Inc()
		return nil, status.Error(codes.AlreadyExists, "already friends")
	}
	now := s.now()
	// 对方已发来待处理申请：直接自动通过，避免相互等待。
	reverse, err := s.repo.GetFriendRequestByPair(ctx, to, from)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query friend request failed", err)
	}
	if reverse != nil && reverse.Status == friendReqPending {
		if err := s.ensureFriendCapacity(ctx, from, to); err != nil {
			return nil, err
		}
		if err := s.repo.CreateFriendPair(ctx, from, to, now); err != nil {
			return nil, errs.Internal(ctx, s.logger, "create friend relation failed", err)
		}
		reverse.Status = friendReqApproved
		reverse.UpdatedAt = now
		if err := s.repo.UpdateFriendRequest(ctx, reverse); err != nil {
			return nil, errs.Internal(ctx, s.logger, "update friend request failed", err)
		}
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "auto_accept").Inc()
		return friendRequestPB(reverse), nil
	}
	existing, err := s.repo.GetFriendRequestByPair(ctx, from, to)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query friend request failed", err)
	}
	if existing != nil {
		if existing.Status == friendReqPending {
			metrics.SocialFriendRequestsTotal.WithLabelValues("send", "duplicate").Inc()
			return friendRequestPB(existing), nil
		}
		// 历史 approved 记录只说明曾经是好友（可能已删除或拉黑解除），
		// 当前好友关系已由上面的 AreFriends 判断，因此这里继续走 SaveFriendRequest 重置为 pending。
	}
	// 每日申请次数：DB 统计近 24 小时窗口，避免跨天时区边界误差；Redis 先做快速拒绝。
	date := s.today()
	if ok, _ := s.allowRedisQuota(ctx, socialstore.FriendRequestQuotaKey(from, date), s.cfg.FriendRequestDailyLimit, 86400); !ok {
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "friend request daily limit reached")
	}
	count, err := s.repo.CountFriendRequestsBySenderSince(ctx, from, now.Add(-24*time.Hour))
	if err == nil && count >= int64(s.cfg.FriendRequestDailyLimit) {
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "friend request daily limit reached")
	}
	row := &model.FriendRequest{
		FromPlayerID: from, ToPlayerID: to, Message: message,
		Status: friendReqPending, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.SaveFriendRequest(ctx, row); err != nil {
		metrics.SocialFriendRequestsTotal.WithLabelValues("send", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "save friend request failed", err)
	}
	metrics.SocialFriendRequestsTotal.WithLabelValues("send", "ok").Inc()
	return friendRequestPB(row), nil
}

// ensureFriendCapacity 校验双方好友数量均未达到配置上限，避免单向超限导致关系不对称。
func (s *Service) ensureFriendCapacity(ctx context.Context, a, b int64) error {
	for _, id := range []int64{a, b} {
		n, err := s.repo.CountFriends(ctx, id)
		if err != nil {
			return errs.Internal(ctx, s.logger, "query friend count failed", err)
		}
		if n >= int64(s.cfg.FriendMaxCount) {
			metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "rejected").Inc()
			return status.Error(codes.FailedPrecondition, "friend list is full")
		}
	}
	return nil
}

// ListFriendRequests 列出收到/发出/全部好友申请；direction 缺省视为 inbox。
func (s *Service) ListFriendRequests(ctx context.Context, req *socialv1.ListFriendRequestsRequest) (*socialv1.ListFriendRequestsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	dir := strings.ToLower(strings.TrimSpace(req.GetDirection()))
	if dir == "" {
		dir = "inbox"
	}
	if dir != "inbox" && dir != "outbox" && dir != "all" {
		return nil, status.Error(codes.InvalidArgument, "direction must be inbox/outbox/all")
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	rows, err := s.repo.ListFriendRequests(ctx, req.GetPlayerId(), dir, limit)
	if err != nil {
		// 非核心读链路：DB 异常时降级返回空列表并打点，由客户端稍后重试。
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		s.logger.Warn("list friend requests failed, degrade to empty", zap.Error(err))
		return &socialv1.ListFriendRequestsReply{}, nil
	}
	out := make([]*socialv1.FriendRequestInfo, 0, len(rows))
	for i := range rows {
		out = append(out, friendRequestPB(&rows[i]))
	}
	return &socialv1.ListFriendRequestsReply{Requests: out}, nil
}

// RespondFriendRequest 同意或拒绝收到的好友申请。
//
// 仅被申请人可处理；重复同意/拒绝按幂等返回当前状态，但已拒绝后不能再追溯同意。
func (s *Service) RespondFriendRequest(ctx context.Context, req *socialv1.RespondFriendRequestRequest) (*socialv1.FriendRequestInfo, error) {
	if req.GetPlayerId() <= 0 || req.GetRequestId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and request_id required")
	}
	row, err := s.repo.GetFriendRequest(ctx, req.GetRequestId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query friend request failed", err)
	}
	if row == nil {
		return nil, status.Error(codes.NotFound, "friend request not found")
	}
	if row.ToPlayerID != req.GetPlayerId() {
		return nil, status.Error(codes.PermissionDenied, "not your friend request")
	}
	now := s.now()
	if req.GetAccept() {
		if row.Status == friendReqApproved {
			metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "duplicate").Inc()
			return friendRequestPB(row), nil
		}
		if row.Status != friendReqPending {
			return nil, status.Error(codes.FailedPrecondition, "friend request is not pending")
		}
		if s.blockedEither(ctx, row.FromPlayerID, row.ToPlayerID) {
			return nil, status.Error(codes.FailedPrecondition, "blocked relationship")
		}
		if err := s.ensureFriendCapacity(ctx, row.FromPlayerID, row.ToPlayerID); err != nil {
			return nil, err
		}
		if err := s.repo.CreateFriendPair(ctx, row.FromPlayerID, row.ToPlayerID, now); err != nil {
			metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "failed").Inc()
			return nil, errs.Internal(ctx, s.logger, "create friend relation failed", err)
		}
		row.Status = friendReqApproved
	} else {
		if row.Status == friendReqRejected {
			metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "duplicate").Inc()
			return friendRequestPB(row), nil
		}
		if row.Status == friendReqApproved {
			return nil, status.Error(codes.FailedPrecondition, "friend request already accepted")
		}
		if row.Status != friendReqPending {
			return nil, status.Error(codes.FailedPrecondition, "friend request is not pending")
		}
		row.Status = friendReqRejected
	}
	row.UpdatedAt = now
	if err := s.repo.UpdateFriendRequest(ctx, row); err != nil {
		metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "update friend request failed", err)
	}
	metrics.SocialFriendRequestsTotal.WithLabelValues("respond", "ok").Inc()
	return friendRequestPB(row), nil
}

// ListFriends 返回好友列表；昵称查询失败时留空，不阻断列表展示。
func (s *Service) ListFriends(ctx context.Context, req *socialv1.ListFriendsRequest) (*socialv1.ListFriendsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 100, 500)
	rows, err := s.repo.ListFriendRelations(ctx, req.GetPlayerId(), limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListFriendsReply{}, nil
	}
	names := s.fetchNames(ctx, rows)
	out := make([]*socialv1.FriendInfo, 0, len(rows))
	for _, row := range rows {
		info := &socialv1.FriendInfo{
			PlayerId: row.FriendID, Nickname: names[row.FriendID], CreatedAt: row.CreatedAt.Unix(),
		}
		if profile, err := s.playerProfile(ctx, row.FriendID); err == nil && profile != nil {
			info.Level = profile.GetLevel()
			if info.Nickname == "" {
				info.Nickname = profile.GetNickname()
			}
		}
		out = append(out, info)
	}
	return &socialv1.ListFriendsReply{Friends: out}, nil
}

// fetchNames 并发查询好友昵称（限制并发度 8），避免列表接口串行 RPC 超时。
func (s *Service) fetchNames(ctx context.Context, rows []model.FriendRelation) map[int64]string {
	names := make(map[int64]string, len(rows))
	if s.player == nil || len(rows) == 0 {
		return names
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, row := range rows {
		row := row
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			name := s.playerName(ctx, row.FriendID)
			if name != "" {
				mu.Lock()
				names[row.FriendID] = name
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return names
}

// DeleteFriend 删除好友关系；不存在时也视为成功（幂等）。
func (s *Service) DeleteFriend(ctx context.Context, req *socialv1.DeleteFriendRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 || req.GetFriendId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and friend_id required")
	}
	if err := s.repo.DeleteFriendPair(ctx, req.GetPlayerId(), req.GetFriendId()); err != nil {
		metrics.SocialFriendRequestsTotal.WithLabelValues("delete", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "delete friend failed", err)
	}
	metrics.SocialFriendRequestsTotal.WithLabelValues("delete", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// BlockPlayer 拉黑玩家；同时解除双向好友关系，阻止后续好友申请、赠礼与助战。
func (s *Service) BlockPlayer(ctx context.Context, req *socialv1.BlockPlayerRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 || req.GetTargetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	if req.GetPlayerId() == req.GetTargetPlayerId() {
		return nil, status.Error(codes.InvalidArgument, "cannot block yourself")
	}
	reason := strings.TrimSpace(req.GetReason())
	if _, msg := s.validateMessage(reason, "reason", 0, 255); msg != "" && reason != "" {
		return nil, status.Error(codes.InvalidArgument, msg)
	}
	if err := s.repo.BlockPlayer(ctx, req.GetPlayerId(), req.GetTargetPlayerId(), reason, s.now()); err != nil {
		metrics.SocialFriendRequestsTotal.WithLabelValues("block", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "block player failed", err)
	}
	metrics.SocialFriendRequestsTotal.WithLabelValues("block", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// UnblockPlayer 解除拉黑；不存在也视为成功（幂等）。
func (s *Service) UnblockPlayer(ctx context.Context, req *socialv1.UnblockPlayerRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 || req.GetTargetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	if err := s.repo.UnblockPlayer(ctx, req.GetPlayerId(), req.GetTargetPlayerId()); err != nil {
		metrics.SocialFriendRequestsTotal.WithLabelValues("unblock", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "unblock player failed", err)
	}
	metrics.SocialFriendRequestsTotal.WithLabelValues("unblock", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// ListBlacklist 返回黑名单列表；读取异常降级为空列表。
func (s *Service) ListBlacklist(ctx context.Context, req *socialv1.ListBlacklistRequest) (*socialv1.ListBlacklistReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 100, 500)
	rows, err := s.repo.ListBlacklist(ctx, req.GetPlayerId(), limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListBlacklistReply{}, nil
	}
	out := make([]*socialv1.BlacklistEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, &socialv1.BlacklistEntry{
			PlayerId: row.PlayerID, BlockedPlayerId: row.BlockedPlayerID,
			Reason: row.Reason, CreatedAt: row.CreatedAt.Unix(),
		})
	}
	return &socialv1.ListBlacklistReply{Entries: out}, nil
}

// SendStaminaGift 向好友赠送每日体力。
//
// 赠送记录先写 pending，(from,to,date) 唯一键保证同一对好友每日只赠一次；
// 发送方/接收方每日上限分别由配置约束，接收方实际体力在 ClaimStaminaGifts 时
// 通过 wallet.Credit(stamina, biz_id=friend-gift:...) 幂等入账，失败可安全重试。
func (s *Service) SendStaminaGift(ctx context.Context, req *socialv1.SendStaminaGiftRequest) (*socialv1.StaminaGiftInfo, error) {
	from, to := req.GetPlayerId(), req.GetFriendId()
	if from <= 0 || to <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and friend_id required")
	}
	if !s.isFriend(ctx, from, to) {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.FailedPrecondition, "not friends")
	}
	if s.blockedEither(ctx, from, to) {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.FailedPrecondition, "blocked relationship")
	}
	date := s.today()
	// 幂等优先：同一对好友当天已存在记录时直接返回原状态，不重复消耗配额或生成新幂等键。
	existing, err := s.repo.GetFriendGiftByDaily(ctx, from, to, date)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query friend gift failed", err)
	}
	if existing != nil {
		metrics.SocialFriendGiftsTotal.WithLabelValues("duplicate").Inc()
		return friendGiftPB(existing), nil
	}
	sendCount, err := s.repo.CountFriendGiftsBySenderDate(ctx, from, date)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "count friend gifts failed", err)
	}
	if sendCount >= int64(s.cfg.FriendGiftDailySendLimit) {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "daily gift send limit reached")
	}
	recvCount, err := s.repo.CountFriendGiftsByReceiverDate(ctx, to, date)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "count received gifts failed", err)
	}
	if recvCount >= int64(s.cfg.FriendGiftDailyReceiveLimit) {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "daily gift receive limit reached")
	}
	// Redis 快速配额：发送/接收分别计数，失效时仍由上面的 DB 统计与唯一键兜底。
	if ok, _ := s.allowRedisQuota(ctx, socialstore.FriendGiftSendQuotaKey(from, date), s.cfg.FriendGiftDailySendLimit, 86400); !ok {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "daily gift send limit reached")
	}
	if ok, _ := s.allowRedisQuota(ctx, socialstore.FriendGiftReceiveQuotaKey(to, date), s.cfg.FriendGiftDailyReceiveLimit, 86400); !ok {
		metrics.SocialFriendGiftsTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "daily gift receive limit reached")
	}
	now := s.now()
	row := &model.FriendGift{
		FromPlayerID: from, ToPlayerID: to, GiftDate: date,
		Amount: s.cfg.FriendGiftAmount, Status: friendGiftPending,
		BizID:     "friend-gift:" + itoa(from) + ":" + itoa(to) + ":" + date,
		CreatedAt: now, UpdatedAt: now,
	}
	created, stored, err := s.repo.CreateFriendGift(ctx, row)
	if err != nil {
		metrics.SocialFriendGiftsTotal.WithLabelValues("failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "create friend gift failed", err)
	}
	if !created {
		if stored == nil {
			return nil, errs.Internal(ctx, s.logger, "create friend gift failed",
				fmt.Errorf("friend gift insert returned no row: from=%d to=%d date=%s", from, to, date))
		}
		metrics.SocialFriendGiftsTotal.WithLabelValues("duplicate").Inc()
		return friendGiftPB(stored), nil
	}
	metrics.SocialFriendGiftsTotal.WithLabelValues("ok").Inc()
	return friendGiftPB(row), nil
}

// ListStaminaGifts 列出收到或送出的体力赠礼记录；读取异常降级为空列表。
func (s *Service) ListStaminaGifts(ctx context.Context, req *socialv1.ListStaminaGiftsRequest) (*socialv1.ListStaminaGiftsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	rows, err := s.repo.ListFriendGifts(ctx, req.GetPlayerId(), req.GetReceived(), limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListStaminaGiftsReply{}, nil
	}
	out := make([]*socialv1.StaminaGiftInfo, 0, len(rows))
	for i := range rows {
		out = append(out, friendGiftPB(&rows[i]))
	}
	return &socialv1.ListStaminaGiftsReply{Gifts: out}, nil
}

// ClaimStaminaGifts 领取待入账/失败的体力赠礼。
//
// 每条赠礼以 BizID 作为 wallet 幂等键；wallet 超时后重试 Claim 不会重复加体力。
// 单条失败只标记该条 failed 并继续处理其他记录，避免一条记录阻塞整批领取。
func (s *Service) ClaimStaminaGifts(ctx context.Context, req *socialv1.ClaimStaminaGiftsRequest) (*socialv1.ClaimStaminaGiftsReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	rows, err := s.repo.ListPendingReceivedGifts(ctx, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query pending gifts failed", err)
	}
	var claimed int32
	var total int64
	var failed int
	for i := range rows {
		row := &rows[i]
		if s.wallet == nil {
			failed++
			continue
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
			PlayerId: playerID, Amount: row.Amount, BizType: "friend_gift", BizId: row.BizID, Currency: "stamina",
		})
		if err != nil {
			failed++
			metrics.SocialDependencyDegradedTotal.WithLabelValues("wallet").Inc()
			_ = s.repo.UpdateFriendGiftStatus(ctx, row.ID, friendGiftFailed)
			continue
		}
		if err := s.repo.UpdateFriendGiftStatus(ctx, row.ID, friendGiftGranted); err != nil {
			// 钱包已入账但状态更新失败：下次 Claim 会再次用同一 BizID 调用 Credit 得到 duplicate，不会重复发放。
			s.logger.Warn("update friend gift status failed",
				zap.Int64("gift_id", row.ID), zap.Error(err))
			continue
		}
		claimed++
		total += row.Amount
	}
	if failed > 0 && claimed == 0 {
		metrics.SocialFriendGiftsTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "wallet service unavailable")
	}
	balance := s.walletBalance(ctx, playerID)
	if claimed > 0 || failed > 0 {
		metrics.SocialFriendGiftsTotal.WithLabelValues("ok").Inc()
	}
	return &socialv1.ClaimStaminaGiftsReply{
		Claimed: claimed, Amount: total, StaminaBalance: balance,
	}, nil
}

// walletBalance 查询指定币种余额，失败返回 0（非核心读降级）。
func (s *Service) walletBalance(ctx context.Context, playerID int64) int64 {
	if s.wallet == nil {
		return 0
	}
	callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
	reply, err := s.wallet.GetBalance(callCtx, &walletv1.GetBalanceRequest{PlayerId: playerID, Currency: "stamina"})
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("wallet").Inc()
		return 0
	}
	return reply.GetBalance()
}

// friendGiftPB 将赠礼模型转换为 proto。
func friendGiftPB(g *model.FriendGift) *socialv1.StaminaGiftInfo {
	if g == nil {
		return nil
	}
	return &socialv1.StaminaGiftInfo{
		Id: g.ID, FromPlayerId: g.FromPlayerID, ToPlayerId: g.ToPlayerID,
		GiftDate: g.GiftDate, Amount: g.Amount, Status: g.Status, BizId: g.BizID,
		CreatedAt: g.CreatedAt.Unix(), UpdatedAt: g.UpdatedAt.Unix(),
	}
}
