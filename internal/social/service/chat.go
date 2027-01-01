package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/internal/social/model"
	"ngame/internal/social/repo"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
	"ngame/pkg/opsauth"
)

// 聊天频道常量。world/guild 由玩家发送，system 仅管理端/系统写入。
const (
	chatChannelWorld  = "world"
	chatChannelGuild  = "guild"
	chatChannelSystem = "system"
)

// chatRecentKey 返回频道最近消息在 Redis 中的缓存键；缓存失效时回查 MySQL。
func chatRecentKey(channel string, guildID int64) string {
	if channel == chatChannelGuild {
		return "social:chat:recent:guild:" + itoa(guildID)
	}
	return "social:chat:recent:" + channel
}

// normalizeChatChannel 归一化并校验频道；缺省视为 world。
func normalizeChatChannel(raw string) (string, error) {
	ch := strings.ToLower(strings.TrimSpace(raw))
	if ch == "" {
		ch = chatChannelWorld
	}
	if ch != chatChannelWorld && ch != chatChannelGuild && ch != chatChannelSystem {
		return "", status.Error(codes.InvalidArgument, "channel must be world/guild/system")
	}
	return ch, nil
}

// resolveGuildChannel 为公会频道校验玩家公会归属；客户端传入的 guild_id 不可信，
// 始终以服务端成员关系为准，避免跨公会窥屏。
func (s *Service) resolveGuildChannel(ctx context.Context, playerID int64, channel string, guildID int64) (int64, error) {
	if channel != chatChannelGuild {
		return 0, nil
	}
	if playerID <= 0 {
		return 0, status.Error(codes.InvalidArgument, "player_id required")
	}
	member, err := s.repo.GetGuildMember(ctx, playerID)
	if err != nil {
		return 0, errs.Internal(ctx, s.logger, "query guild membership failed", err)
	}
	if member == nil {
		return 0, status.Error(codes.FailedPrecondition, "not in guild")
	}
	if guildID > 0 && guildID != member.GuildID {
		return 0, status.Error(codes.PermissionDenied, "not a member of this guild")
	}
	return member.GuildID, nil
}

// SendChatMessage 发送世界/公会聊天消息。
//
// 校验顺序：内容长度/控制字符/敏感词 → 账号封禁与禁言 → 公会归属 → Redis 频率限流 → 落库与缓存。
// 禁言复用 account.mute_until；account 依赖异常时拒绝发送（写链路不降级，避免绕过禁言）。
func (s *Service) SendChatMessage(ctx context.Context, req *socialv1.SendChatMessageRequest) (*socialv1.ChatMessageInfo, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	channel, err := normalizeChatChannel(req.GetChannel())
	if err != nil {
		return nil, err
	}
	if channel == chatChannelSystem {
		return nil, status.Error(codes.PermissionDenied, "cannot send system message")
	}
	content, reason := s.validateMessage(req.GetContent(), "content", 1, s.cfg.ChatMaxLength)
	if reason != "" {
		metrics.SocialChatRejectedTotal.WithLabelValues("invalid").Inc()
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	muted, err := s.accountStatus(ctx, playerID)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.PermissionDenied {
			metrics.SocialChatRejectedTotal.WithLabelValues("muted").Inc()
			return nil, status.Error(codes.PermissionDenied, "account banned")
		}
		if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
			return nil, status.Error(codes.PermissionDenied, "account not found")
		}
		metrics.SocialDependencyDegradedTotal.WithLabelValues("account").Inc()
		return nil, status.Error(codes.Unavailable, "account service unavailable")
	}
	if muted {
		metrics.SocialChatRejectedTotal.WithLabelValues("muted").Inc()
		return nil, status.Error(codes.PermissionDenied, "you are muted")
	}
	guildID, err := s.resolveGuildChannel(ctx, playerID, channel, req.GetGuildId())
	if err != nil {
		metrics.SocialChatMessagesTotal.WithLabelValues(channel, "rejected").Inc()
		return nil, err
	}
	// 频率限流：Redis 原子计数（1 分钟窗口）；Redis 不可用时降级放行，由账号禁言与内容校验兜底。
	if s.rdb != nil {
		key := "quota:chat:" + itoa(playerID)
		res, err := incrWithTTL.Run(ctx, s.rdb, []string{key}, 60).Int()
		if err != nil {
			metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
		} else if res > s.cfg.ChatRateLimitPerMinute {
			metrics.SocialChatRejectedTotal.WithLabelValues("rate_limit").Inc()
			metrics.SocialChatMessagesTotal.WithLabelValues(channel, "rejected").Inc()
			return nil, status.Error(codes.ResourceExhausted, "chat rate limit exceeded")
		}
	}
	name := strings.TrimSpace(req.GetPlayerName())
	if name == "" {
		name = s.playerName(ctx, playerID)
	}
	if len(name) > 64 {
		name = name[:64]
	}
	now := s.now()
	msg := &model.ChatMessage{
		ID: s.ids.Next(), Channel: channel, GuildID: guildID,
		SenderID: playerID, SenderName: name, Content: content,
		Status: repo.ChatStatusVisible, CreatedAt: now,
	}
	if err := s.repo.CreateChatMessage(ctx, msg); err != nil {
		metrics.SocialChatMessagesTotal.WithLabelValues(channel, "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "save chat message failed", err)
	}
	s.pushChatCache(ctx, msg)
	metrics.SocialChatMessagesTotal.WithLabelValues(channel, "ok").Inc()
	return chatMessagePB(msg), nil
}

// pushChatCache 将新消息追加到 Redis 最近消息列表并裁剪到配置上限；失败仅降级打点。
func (s *Service) pushChatCache(ctx context.Context, msg *model.ChatMessage) {
	if s.rdb == nil {
		return
	}
	key := chatRecentKey(msg.Channel, msg.GuildID)
	raw, err := json.Marshal(chatMessagePB(msg))
	if err != nil {
		return
	}
	pipe := s.rdb.Pipeline()
	pipe.RPush(ctx, key, raw)
	pipe.LTrim(ctx, key, int64(-s.cfg.ChatRecentCacheSize), -1)
	pipe.Expire(ctx, key, 24*time.Hour)
	if _, err := pipe.Exec(ctx); err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
	}
}

// invalidateChatCache 删除频道缓存，下次拉取时从 MySQL 重建。
func (s *Service) invalidateChatCache(ctx context.Context, channel string, guildID int64) {
	if s.rdb == nil {
		return
	}
	if err := s.rdb.Del(ctx, chatRecentKey(channel, guildID)).Err(); err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
	}
}

// ListChatMessages 按 since_id 拉取频道消息（升序，最多 limit 条），供短轮询使用。
//
// 先查 Redis 最近消息缓存；缓存缺失或查询范围超出缓存时回退 MySQL，
// 保证重启/缓存淘汰后历史消息仍可补齐。读取异常时降级返回空列表。
func (s *Service) ListChatMessages(ctx context.Context, req *socialv1.ListChatMessagesRequest) (*socialv1.ListChatMessagesReply, error) {
	channel, err := normalizeChatChannel(req.GetChannel())
	if err != nil {
		return nil, err
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	sinceID := req.GetSinceId()
	if sinceID < 0 {
		sinceID = 0
	}
	guildID := req.GetGuildId()
	if channel == chatChannelGuild {
		// 公会频道只解析一次成员关系：系统频道对全员广播无需公会归属。
		guildID, err = s.resolveGuildChannel(ctx, req.GetPlayerId(), channel, guildID)
		if err != nil {
			return nil, err
		}
	}
	if cached := s.readChatCache(ctx, channel, guildID, sinceID, limit); len(cached) > 0 {
		return &socialv1.ListChatMessagesReply{Messages: cached}, nil
	}
	rows, err := s.repo.ListChatMessagesSince(ctx, channel, guildID, sinceID, limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		s.logger.Warn("list chat messages failed, degrade to empty", zap.Error(err))
		return &socialv1.ListChatMessagesReply{}, nil
	}
	out := make([]*socialv1.ChatMessageInfo, 0, len(rows))
	for i := range rows {
		out = append(out, chatMessagePB(&rows[i]))
	}
	return &socialv1.ListChatMessagesReply{Messages: out}, nil
}

// readChatCache 从 Redis 读取最近消息并过滤 since_id；返回空表示需要回查数据库。
func (s *Service) readChatCache(ctx context.Context, channel string, guildID, sinceID int64, limit int) []*socialv1.ChatMessageInfo {
	if s.rdb == nil {
		return nil
	}
	key := chatRecentKey(channel, guildID)
	items, err := s.rdb.LRange(ctx, key, 0, -1).Result()
	if err != nil {
		if err.Error() != "redis: nil" {
			metrics.SocialDependencyDegradedTotal.WithLabelValues("redis").Inc()
		}
		return nil
	}
	if len(items) == 0 {
		return nil
	}
	// 缓存只保留最近若干条消息，since_id=0 或早于缓存最早消息时无法保证区间完整，
	// 必须回查数据库补齐，避免缓存裁剪/淘汰后漏掉区间内更早的消息。
	var first socialv1.ChatMessageInfo
	if err := json.Unmarshal([]byte(items[0]), &first); err != nil {
		return nil
	}
	if sinceID == 0 || sinceID < first.Id-1 {
		return nil
	}
	out := make([]*socialv1.ChatMessageInfo, 0, limit)
	for _, item := range items {
		var msg socialv1.ChatMessageInfo
		if err := json.Unmarshal([]byte(item), &msg); err != nil {
			continue
		}
		if msg.Id <= sinceID || msg.Status != repo.ChatStatusVisible {
			continue
		}
		out = append(out, &msg)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ReportChatMessage 举报聊天消息；同一玩家对同一消息重复举报按幂等返回原举报单。
func (s *Service) ReportChatMessage(ctx context.Context, req *socialv1.ReportChatMessageRequest) (*socialv1.ChatReportInfo, error) {
	if req.GetPlayerId() <= 0 || req.GetMessageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and message_id required")
	}
	reason, reasonErr := s.validateMessage(req.GetReason(), "reason", 1, 255)
	if reasonErr != "" {
		return nil, status.Error(codes.InvalidArgument, reasonErr)
	}
	msg, err := s.repo.GetChatMessage(ctx, req.GetMessageId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query chat message failed", err)
	}
	if msg == nil || msg.Status != repo.ChatStatusVisible {
		return nil, status.Error(codes.NotFound, "message not found")
	}
	now := s.now()
	row := &model.ChatReport{
		MessageID: req.GetMessageId(), ReporterID: req.GetPlayerId(), Reason: reason,
		Status: repo.ChatReportOpen, CreatedAt: now, UpdatedAt: now,
	}
	created, stored, err := s.repo.CreateChatReport(ctx, row)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "create chat report failed", err)
	}
	if !created && stored == nil {
		return nil, errs.Internal(ctx, s.logger, "create chat report failed",
			fmt.Errorf("chat report insert returned no row: message_id=%d reporter_id=%d", req.GetMessageId(), req.GetPlayerId()))
	}
	if !created {
		return chatReportPB(stored), nil
	}
	// 举报落审计，便于后续核查恶意举报与处理时效；审计失败不阻断举报结果。
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.chat.report", TargetType: "chat_message", TargetID: msg.ID, Operator: "player:" + itoa(req.GetPlayerId()), OperatorID: 0, RequestID: "", Params: map[string]any{"reason": reason}, Err: nil})
	return chatReportPB(row), nil
}

// AdminSendSystemMessage 管理端发送系统广播消息（channel=system）。
func (s *Service) AdminSendSystemMessage(ctx context.Context, req *socialv1.AdminSendSystemMessageRequest) (*socialv1.ChatMessageInfo, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:write"); err != nil {
		return nil, err
	}
	content, reason := s.validateMessage(req.GetContent(), "content", 1, s.cfg.ChatMaxLength)
	if reason != "" {
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	now := s.now()
	msg := &model.ChatMessage{
		ID: s.ids.Next(), Channel: chatChannelSystem, SenderID: 0,
		SenderName: "system", Content: content, Status: repo.ChatStatusVisible, CreatedAt: now,
	}
	var opErr error
	err := s.repo.CreateChatMessage(ctx, msg)
	if err != nil {
		opErr = errs.Internal(ctx, s.logger, "save system message failed", err)
		metrics.SocialChatMessagesTotal.WithLabelValues(chatChannelSystem, "failed").Inc()
	} else {
		s.pushChatCache(ctx, msg)
		metrics.SocialChatMessagesTotal.WithLabelValues(chatChannelSystem, "ok").Inc()
	}
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.system_message.send", TargetType: "chat_message", TargetID: msg.ID, Operator: req.GetOperator(), OperatorID: req.GetOperatorId(), RequestID: req.GetRequestId(), Params: map[string]any{"content_len": len(content)}, Err: opErr})
	return chatMessagePB(msg), opErr
}

// AdminDeleteChatMessage 管理端软删除聊天消息，保留原始内容供审计追溯。
func (s *Service) AdminDeleteChatMessage(ctx context.Context, req *socialv1.AdminDeleteChatMessageRequest) (*socialv1.ChatMessageInfo, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:write"); err != nil {
		return nil, err
	}
	if req.GetMessageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "message_id required")
	}
	reason, reasonErr := s.validateMessage(req.GetReason(), "reason", 1, 255)
	if reasonErr != "" {
		return nil, status.Error(codes.InvalidArgument, reasonErr)
	}
	before, err := s.repo.GetChatMessage(ctx, req.GetMessageId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query chat message failed", err)
	}
	if before == nil {
		return nil, status.Error(codes.NotFound, "message not found")
	}
	// 幂等：已删除消息直接返回当前状态，但仍记录审计以保留本次操作意图。
	var updated *model.ChatMessage
	var opErr error
	if before.Status == repo.ChatStatusDeleted {
		updated = before
	} else {
		updated, err = s.repo.MarkChatMessageDeleted(ctx, req.GetMessageId(), req.GetOperatorId(), reason)
		if err != nil {
			opErr = errs.Internal(ctx, s.logger, "delete chat message failed", err)
		}
	}
	if opErr == nil {
		s.invalidateChatCache(ctx, before.Channel, before.GuildID)
	}
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.chat_message.delete", TargetType: "chat_message", TargetID: req.GetMessageId(), Operator: req.GetOperator(), OperatorID: req.GetOperatorId(), RequestID: req.GetRequestId(), Params: map[string]any{"reason": reason}, Err: opErr})
	if opErr != nil {
		return nil, opErr
	}
	return chatMessagePB(updated), nil
}

// AdminListChatReports 管理端按状态查看举报列表。
func (s *Service) AdminListChatReports(ctx context.Context, req *socialv1.AdminListChatReportsRequest) (*socialv1.ListChatReportsReply, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:read"); err != nil {
		return nil, err
	}
	statusFilter := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	if statusFilter != "" && statusFilter != repo.ChatReportOpen &&
		statusFilter != repo.ChatReportDeleted && statusFilter != repo.ChatReportDismiss {
		return nil, status.Error(codes.InvalidArgument, "status must be open/deleted/dismissed")
	}
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	rows, err := s.repo.ListChatReports(ctx, statusFilter, limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListChatReportsReply{}, nil
	}
	out := make([]*socialv1.ChatReportInfo, 0, len(rows))
	for i := range rows {
		out = append(out, chatReportPB(&rows[i]))
	}
	return &socialv1.ListChatReportsReply{Reports: out}, nil
}

// AdminResolveChatReport 管理端处理举报：delete=删除消息并标记，dismiss=驳回。
func (s *Service) AdminResolveChatReport(ctx context.Context, req *socialv1.AdminResolveChatReportRequest) (*socialv1.ChatReportInfo, error) {
	if err := s.ops.Authorize(ctx, req.GetOperatorId(), req.GetOperator(), "social:write"); err != nil {
		return nil, err
	}
	if req.GetReportId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "report_id required")
	}
	action := strings.ToLower(strings.TrimSpace(req.GetAction()))
	if action != "delete" && action != "dismiss" {
		return nil, status.Error(codes.InvalidArgument, "action must be delete or dismiss")
	}
	remark := strings.TrimSpace(req.GetRemark())
	if len(remark) > 255 {
		return nil, status.Error(codes.InvalidArgument, "remark too long")
	}
	report, err := s.repo.GetChatReport(ctx, req.GetReportId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query chat report failed", err)
	}
	if report == nil {
		return nil, status.Error(codes.NotFound, "chat report not found")
	}
	targetStatus := repo.ChatReportDismiss
	if action == "delete" {
		targetStatus = repo.ChatReportDeleted
	}
	var opErr error
	if report.Status != repo.ChatReportOpen {
		// 已处理举报再处理属于幂等返回，不改写首次处理人。
		if report.Status != targetStatus {
			return nil, status.Error(codes.FailedPrecondition, "report already handled")
		}
	} else {
		if action == "delete" {
			if msg, err := s.repo.GetChatMessage(ctx, report.MessageID); err == nil && msg != nil {
				if msg.Status != repo.ChatStatusDeleted {
					if _, err := s.repo.MarkChatMessageDeleted(ctx, msg.ID, req.GetOperatorId(), "report:"+req.GetRemark()); err != nil {
						opErr = errs.Internal(ctx, s.logger, "delete reported message failed", err)
					} else {
						s.invalidateChatCache(ctx, msg.Channel, msg.GuildID)
					}
				}
			}
		}
		if opErr == nil {
			updated, err := s.repo.UpdateChatReport(ctx, report.ID, targetStatus, req.GetOperator(), remark)
			if err != nil {
				opErr = errs.Internal(ctx, s.logger, "update chat report failed", err)
			} else {
				report = updated
			}
		}
	}
	s.ops.Audit(ctx, opsauth.AuditEntry{Action: "social.chat_report.resolve", TargetType: "chat_report", TargetID: req.GetReportId(), Operator: req.GetOperator(), OperatorID: req.GetOperatorId(), RequestID: req.GetRequestId(), Params: map[string]any{"action": action, "remark": remark}, Err: opErr})
	if opErr != nil {
		return nil, opErr
	}
	return chatReportPB(report), nil
}

// chatMessagePB 将聊天消息模型转换为 proto。
func chatMessagePB(m *model.ChatMessage) *socialv1.ChatMessageInfo {
	if m == nil {
		return nil
	}
	return &socialv1.ChatMessageInfo{
		Id: m.ID, Channel: m.Channel, GuildId: m.GuildID, SenderId: m.SenderID,
		SenderName: m.SenderName, Content: m.Content, Status: m.Status,
		CreatedAt: m.CreatedAt.Unix(),
	}
}

// chatReportPB 将举报模型转换为 proto。
func chatReportPB(r *model.ChatReport) *socialv1.ChatReportInfo {
	if r == nil {
		return nil
	}
	return &socialv1.ChatReportInfo{
		Id: r.ID, MessageId: r.MessageID, ReporterId: r.ReporterID, Reason: r.Reason,
		Status: r.Status, Handler: r.Handler, Remark: r.Remark,
		CreatedAt: r.CreatedAt.Unix(), UpdatedAt: r.UpdatedAt.Unix(),
	}
}
