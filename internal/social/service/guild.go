package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/social/model"
	"ngame/internal/social/repo"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
)

const (
	guildRoleLeader  = "leader"
	guildRoleOfficer = "officer"
	guildRoleMember  = "member"

	guildJoinOpen     = "open"
	guildJoinApproval = "approval"

	guildDonateBizType = "guild_donate"
)

// invalidGuildName 检查公会名称合法性（2~32 字符、无控制字符与敏感词）。
func (s *Service) validateGuildName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(name)
	if n < 2 || n > 32 {
		return "", status.Error(codes.InvalidArgument, "guild name must be 2-32 characters")
	}
	if _, reason := s.validateMessage(name, "guild name", 2, 32); reason != "" {
		return "", status.Error(codes.InvalidArgument, reason)
	}
	return name, nil
}

// CreateGuild 创建公会并自动成为会长。
func (s *Service) CreateGuild(ctx context.Context, req *socialv1.CreateGuildRequest) (*socialv1.GuildInfo, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	name, err := s.validateGuildName(req.GetName())
	if err != nil {
		return nil, err
	}
	notice := strings.TrimSpace(req.GetNotice())
	if _, reason := s.validateMessage(notice, "notice", 0, 512); reason != "" && notice != "" {
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	joinType := strings.ToLower(strings.TrimSpace(req.GetJoinType()))
	if joinType == "" {
		joinType = guildJoinOpen
	}
	if joinType != guildJoinOpen && joinType != guildJoinApproval {
		return nil, status.Error(codes.InvalidArgument, "join_type must be open or approval")
	}
	if m, err := s.repo.GetGuildMember(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild membership failed", err)
	} else if m != nil {
		metrics.SocialGuildActionsTotal.WithLabelValues("create", "rejected").Inc()
		return nil, status.Error(codes.AlreadyExists, "already in guild")
	}
	if existing, err := s.repo.GetGuildByName(ctx, name); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild failed", err)
	} else if existing != nil {
		return nil, status.Error(codes.AlreadyExists, "guild name taken")
	}
	now := s.now()
	guildID := s.ids.Next()
	guild := &model.Guild{
		ID: guildID, Name: name, Notice: notice, LeaderID: playerID,
		Level: 1, Exp: 0, MemberCount: 1, MaxMembers: int32(s.cfg.GuildMaxMembers),
		JoinType: joinType, Status: repo.GuildStatusActive, CreatedAt: now, UpdatedAt: now,
	}
	leader := &model.GuildMember{
		PlayerID: playerID, GuildID: guildID, Role: guildRoleLeader, Contribution: 0, JoinedAt: now,
	}
	if err := s.repo.CreateGuildWithLeader(ctx, guild, leader); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil, status.Error(codes.AlreadyExists, "guild name taken or already in guild")
		}
		metrics.SocialGuildActionsTotal.WithLabelValues("create", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "create guild failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("create", "ok").Inc()
	return guildPB(guild), nil
}

// GetMyGuild 返回玩家所在公会详情、个人角色/贡献与成员列表。
func (s *Service) GetMyGuild(ctx context.Context, req *socialv1.GetMyGuildRequest) (*socialv1.GuildDetail, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	member, err := s.repo.GetGuildMember(ctx, req.GetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild membership failed", err)
	}
	if member == nil {
		return nil, status.Error(codes.NotFound, "not in guild")
	}
	guild, err := s.repo.GetGuild(ctx, member.GuildID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild failed", err)
	}
	if guild == nil {
		return nil, status.Error(codes.NotFound, "guild not found")
	}
	members, err := s.repo.ListGuildMembers(ctx, guild.ID, s.cfg.GuildMaxMembers)
	if err != nil {
		// 成员列表读取失败不影响公会主体返回，降级为空列表。
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		members = nil
	}
	out := &socialv1.GuildDetail{
		Guild: guildPB(guild), MyRole: member.Role, MyContribution: member.Contribution,
		Members: make([]*socialv1.GuildMemberInfo, 0, len(members)),
	}
	for _, m := range members {
		out.Members = append(out.Members, &socialv1.GuildMemberInfo{
			PlayerId: m.PlayerID, Role: m.Role, Contribution: m.Contribution, JoinedAt: m.JoinedAt.Unix(),
		})
	}
	return out, nil
}

// ListGuilds 按关键字分页查询公会列表。
func (s *Service) ListGuilds(ctx context.Context, req *socialv1.ListGuildsRequest) (*socialv1.ListGuildsReply, error) {
	keyword := strings.TrimSpace(req.GetKeyword())
	if utf8.RuneCountInString(keyword) > 32 {
		return nil, status.Error(codes.InvalidArgument, "keyword too long")
	}
	limit := normalizeLimit(req.GetLimit(), 20, 100)
	offset := int(req.GetOffset())
	if offset < 0 {
		offset = 0
	}
	rows, err := s.repo.ListGuilds(ctx, keyword, limit, offset)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListGuildsReply{}, nil
	}
	out := make([]*socialv1.GuildInfo, 0, len(rows))
	for i := range rows {
		out = append(out, guildPB(&rows[i]))
	}
	return &socialv1.ListGuildsReply{Guilds: out}, nil
}

// ApplyGuild 申请加入公会；join_type=open 时直接加入并记录通过状态。
func (s *Service) ApplyGuild(ctx context.Context, req *socialv1.ApplyGuildRequest) (*socialv1.GuildApplicationInfo, error) {
	playerID, guildID := req.GetPlayerId(), req.GetGuildId()
	if playerID <= 0 || guildID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and guild_id required")
	}
	message := strings.TrimSpace(req.GetMessage())
	if _, reason := s.validateMessage(message, "message", 0, 255); reason != "" && message != "" {
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	if m, err := s.repo.GetGuildMember(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild membership failed", err)
	} else if m != nil {
		return nil, status.Error(codes.AlreadyExists, "already in guild")
	}
	guild, err := s.repo.GetGuild(ctx, guildID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild failed", err)
	}
	if guild == nil {
		return nil, status.Error(codes.NotFound, "guild not found")
	}
	now := s.now()
	if guild.JoinType == guildJoinOpen {
		err := s.repo.JoinGuildAtomically(ctx, guildID, playerID, guildRoleMember, s.cfg.GuildMaxMembers)
		if err != nil {
			return nil, s.guildJoinError(ctx, err)
		}
		row := &model.GuildApplication{
			GuildID: guildID, PlayerID: playerID, Message: message,
			Status: repo.ApplicationApproved, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.repo.SaveGuildApplication(ctx, row); err != nil {
			s.logger.Warn("save auto-approved guild application failed", zap.Error(err))
		}
		metrics.SocialGuildActionsTotal.WithLabelValues("join", "ok").Inc()
		return guildApplicationPB(row), nil
	}
	existing, err := s.repo.GetGuildApplicationByPair(ctx, guildID, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild application failed", err)
	}
	if existing != nil && existing.Status == repo.ApplicationPending {
		metrics.SocialGuildActionsTotal.WithLabelValues("apply", "duplicate").Inc()
		return guildApplicationPB(existing), nil
	}
	row := &model.GuildApplication{
		GuildID: guildID, PlayerID: playerID, Message: message,
		Status: repo.ApplicationPending, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.SaveGuildApplication(ctx, row); err != nil {
		metrics.SocialGuildActionsTotal.WithLabelValues("apply", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "save guild application failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("apply", "ok").Inc()
	return guildApplicationPB(row), nil
}

// ListGuildApplications 供会长/官员查看本公会入会申请。
func (s *Service) ListGuildApplications(ctx context.Context, req *socialv1.ListGuildApplicationsRequest) (*socialv1.ListGuildApplicationsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	member, guild, err := s.requireGuildRole(ctx, req.GetPlayerId(), guildRoleOfficer)
	if err != nil {
		return nil, err
	}
	_ = member
	limit := normalizeLimit(req.GetLimit(), 50, 200)
	rows, err := s.repo.ListGuildApplications(ctx, guild.ID, repo.ApplicationPending, limit)
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("mysql").Inc()
		return &socialv1.ListGuildApplicationsReply{}, nil
	}
	out := make([]*socialv1.GuildApplicationInfo, 0, len(rows))
	for i := range rows {
		out = append(out, guildApplicationPB(&rows[i]))
	}
	return &socialv1.ListGuildApplicationsReply{Applications: out}, nil
}

// RespondGuildApplication 审批入会申请；仅会长/官员可操作。
func (s *Service) RespondGuildApplication(ctx context.Context, req *socialv1.RespondGuildApplicationRequest) (*socialv1.GuildApplicationInfo, error) {
	if req.GetPlayerId() <= 0 || req.GetApplicationId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and application_id required")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if actor.Role != guildRoleLeader && actor.Role != guildRoleOfficer {
		return nil, status.Error(codes.PermissionDenied, "guild leader or officer required")
	}
	app, err := s.repo.GetGuildApplication(ctx, req.GetApplicationId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild application failed", err)
	}
	if app == nil {
		return nil, status.Error(codes.NotFound, "guild application not found")
	}
	if app.GuildID != guild.ID {
		return nil, status.Error(codes.PermissionDenied, "application not in your guild")
	}
	if req.GetAccept() {
		if app.Status == repo.ApplicationApproved {
			metrics.SocialGuildActionsTotal.WithLabelValues("approve", "duplicate").Inc()
			return guildApplicationPB(app), nil
		}
		if app.Status != repo.ApplicationPending {
			return nil, status.Error(codes.FailedPrecondition, "application is not pending")
		}
		if _, err := s.repo.GetGuildMember(ctx, app.PlayerID); err != nil {
			return nil, errs.Internal(ctx, s.logger, "query guild membership failed", err)
		} else if m, _ := s.repo.GetGuildMember(ctx, app.PlayerID); m != nil {
			return nil, status.Error(codes.FailedPrecondition, "player already in guild")
		}
		if err := s.repo.JoinGuildAtomically(ctx, guild.ID, app.PlayerID, guildRoleMember, s.cfg.GuildMaxMembers); err != nil {
			return nil, s.guildJoinError(ctx, err)
		}
		app.Status = repo.ApplicationApproved
	} else {
		if app.Status == repo.ApplicationRejected {
			return guildApplicationPB(app), nil
		}
		if app.Status != repo.ApplicationPending {
			return nil, status.Error(codes.FailedPrecondition, "application is not pending")
		}
		app.Status = repo.ApplicationRejected
	}
	if err := s.repo.UpdateGuildApplicationStatus(ctx, app.ID, app.Status); err != nil {
		metrics.SocialGuildActionsTotal.WithLabelValues("respond", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "update guild application failed", err)
	}
	app.UpdatedAt = s.now()
	metrics.SocialGuildActionsTotal.WithLabelValues("respond", "ok").Inc()
	return guildApplicationPB(app), nil
}

// LeaveGuild 退出公会；会长在有其他成员时必须先转让或解散。
func (s *Service) LeaveGuild(ctx context.Context, req *socialv1.LeaveGuildRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	member, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// 未加入公会时退出按幂等成功处理，避免客户端重试报错。
			return &socialv1.OkReply{Ok: true}, nil
		}
		return nil, err
	}
	if member.Role == guildRoleLeader {
		count, err := s.repo.CountGuildMembers(ctx, guild.ID)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "count guild members failed", err)
		}
		if count > 1 {
			return nil, status.Error(codes.FailedPrecondition, "leader must transfer leadership or disband guild first")
		}
		if err := s.repo.DisbandGuild(ctx, guild.ID); err != nil {
			return nil, errs.Internal(ctx, s.logger, "disband guild failed", err)
		}
	} else if err := s.repo.DeleteGuildMember(ctx, guild.ID, req.GetPlayerId()); err != nil {
		return nil, errs.Internal(ctx, s.logger, "leave guild failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("leave", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// KickGuildMember 踢出公会成员；官员只能踢普通成员，会长可踢任何非会长成员。
func (s *Service) KickGuildMember(ctx context.Context, req *socialv1.KickGuildMemberRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 || req.GetTargetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if actor.Role != guildRoleLeader && actor.Role != guildRoleOfficer {
		return nil, status.Error(codes.PermissionDenied, "guild leader or officer required")
	}
	if actor.PlayerID == req.GetTargetPlayerId() {
		return nil, status.Error(codes.InvalidArgument, "cannot kick yourself")
	}
	target, err := s.repo.GetGuildMemberInGuild(ctx, guild.ID, req.GetTargetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query target member failed", err)
	}
	if target == nil {
		// 目标已不在公会时踢人幂等成功。
		return &socialv1.OkReply{Ok: true}, nil
	}
	if target.Role == guildRoleLeader {
		return nil, status.Error(codes.PermissionDenied, "cannot kick guild leader")
	}
	if actor.Role == guildRoleOfficer && target.Role == guildRoleOfficer {
		return nil, status.Error(codes.PermissionDenied, "officer cannot kick another officer")
	}
	if err := s.repo.DeleteGuildMember(ctx, guild.ID, target.PlayerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "kick member failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("kick", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// SetGuildMemberRole 设置官员/普通成员；仅会长可调整角色。
func (s *Service) SetGuildMemberRole(ctx context.Context, req *socialv1.SetGuildMemberRoleRequest) (*socialv1.GuildMemberInfo, error) {
	if req.GetPlayerId() <= 0 || req.GetTargetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	role := strings.ToLower(strings.TrimSpace(req.GetRole()))
	if role != guildRoleOfficer && role != guildRoleMember {
		return nil, status.Error(codes.InvalidArgument, "role must be officer or member")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if actor.Role != guildRoleLeader {
		return nil, status.Error(codes.PermissionDenied, "guild leader required")
	}
	if actor.PlayerID == req.GetTargetPlayerId() {
		return nil, status.Error(codes.InvalidArgument, "cannot change own role")
	}
	target, err := s.repo.GetGuildMemberInGuild(ctx, guild.ID, req.GetTargetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query target member failed", err)
	}
	if target == nil {
		return nil, status.Error(codes.NotFound, "member not found")
	}
	if target.Role == guildRoleLeader {
		return nil, status.Error(codes.FailedPrecondition, "cannot change leader role")
	}
	if err := s.repo.UpdateMemberRole(ctx, guild.ID, target.PlayerID, role); err != nil {
		return nil, errs.Internal(ctx, s.logger, "update member role failed", err)
	}
	target.Role = role
	metrics.SocialGuildActionsTotal.WithLabelValues("set_role", "ok").Inc()
	return &socialv1.GuildMemberInfo{
		PlayerId: target.PlayerID, Role: target.Role, Contribution: target.Contribution,
		JoinedAt: target.JoinedAt.Unix(),
	}, nil
}

// TransferGuildLeader 转让会长；仅现任会长可操作。
func (s *Service) TransferGuildLeader(ctx context.Context, req *socialv1.TransferGuildLeaderRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 || req.GetTargetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and target_player_id required")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if actor.Role != guildRoleLeader {
		return nil, status.Error(codes.PermissionDenied, "guild leader required")
	}
	if actor.PlayerID == req.GetTargetPlayerId() {
		return nil, status.Error(codes.InvalidArgument, "cannot transfer to yourself")
	}
	target, err := s.repo.GetGuildMemberInGuild(ctx, guild.ID, req.GetTargetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query target member failed", err)
	}
	if target == nil {
		return nil, status.Error(codes.NotFound, "member not found")
	}
	if err := s.repo.TransferGuildLeader(ctx, guild.ID, actor.PlayerID, target.PlayerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "transfer leader failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("transfer", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// UpdateGuild 修改公会公告与加入方式；会长/官员可操作。
func (s *Service) UpdateGuild(ctx context.Context, req *socialv1.UpdateGuildRequest) (*socialv1.GuildInfo, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if actor.Role != guildRoleLeader && actor.Role != guildRoleOfficer {
		return nil, status.Error(codes.PermissionDenied, "guild leader or officer required")
	}
	notice := strings.TrimSpace(req.GetNotice())
	if _, reason := s.validateMessage(notice, "notice", 0, 512); reason != "" && notice != "" {
		return nil, status.Error(codes.InvalidArgument, reason)
	}
	joinType := strings.ToLower(strings.TrimSpace(req.GetJoinType()))
	if joinType != "" && joinType != guildJoinOpen && joinType != guildJoinApproval {
		return nil, status.Error(codes.InvalidArgument, "join_type must be open or approval")
	}
	guild.Notice = notice
	if joinType != "" {
		guild.JoinType = joinType
	}
	guild.UpdatedAt = s.now()
	if err := s.repo.UpdateGuild(ctx, guild); err != nil {
		return nil, errs.Internal(ctx, s.logger, "update guild failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("update", "ok").Inc()
	return guildPB(guild), nil
}

// DisbandGuild 解散公会；仅会长可操作，重复解散按幂等成功处理。
func (s *Service) DisbandGuild(ctx context.Context, req *socialv1.DisbandGuildRequest) (*socialv1.OkReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	actor, guild, err := s.requireGuild(ctx, req.GetPlayerId())
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return &socialv1.OkReply{Ok: true}, nil
		}
		return nil, err
	}
	if actor.Role != guildRoleLeader {
		return nil, status.Error(codes.PermissionDenied, "guild leader required")
	}
	if err := s.repo.DisbandGuild(ctx, guild.ID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "disband guild failed", err)
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("disband", "ok").Inc()
	return &socialv1.OkReply{Ok: true}, nil
}

// DonateGuild 每日金币捐献：复用 wallet 幂等扣款并增加个人贡献、公会经验与等级。
//
// 状态机：先写 pending 占位（唯一键 player+date），再 wallet.Debit(biz_id=占位 biz_id)；
// 扣款成功但 DB 后续更新失败时保留 pending，重试会命中 wallet duplicate 并补齐贡献/经验，
// 保证资金已扣但贡献不丢且不会重复扣款。余额不足标记 failed 允许充值后当日重试。
func (s *Service) DonateGuild(ctx context.Context, req *socialv1.DonateGuildRequest) (*socialv1.DonateGuildReply, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	member, guild, err := s.requireGuild(ctx, playerID)
	if err != nil {
		return nil, err
	}
	date := s.today()
	existing, err := s.repo.GetGuildDonationByDate(ctx, playerID, date)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query guild donation failed", err)
	}
	if existing != nil && existing.Status == repo.DonationPaid {
		metrics.SocialGuildActionsTotal.WithLabelValues("donate", "duplicate").Inc()
		return &socialv1.DonateGuildReply{
			Duplicate: true, Gold: existing.Gold, ExpGain: existing.ExpGain,
			Contribution: member.Contribution, GuildLevel: guild.Level, GuildExp: guild.Exp,
			GoldBalance: s.walletGoldBalance(ctx, playerID),
		}, nil
	}
	now := s.now()
	row := existing
	if row == nil {
		row = &model.GuildDonation{
			PlayerID: playerID, DonateDate: date, GuildID: guild.ID,
			Gold: s.cfg.GuildDonateGold, ExpGain: s.cfg.GuildDonateExp,
			Contribution: s.cfg.GuildDonateContribution,
			BizID:        "guild_donate:" + itoa(playerID) + ":" + date,
			Status:       repo.DonationPending, CreatedAt: now,
		}
		created, stored, err := s.repo.CreateGuildDonation(ctx, row)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "create guild donation failed", err)
		}
		if !created {
			row = stored
		}
	} else {
		// 之前因余额不足失败的占位；重置 pending 后重新走钱包幂等扣款（失败流水不入账）。
		if err := s.repo.UpdateGuildDonationStatus(ctx, row.ID, repo.DonationPending); err != nil {
			return nil, errs.Internal(ctx, s.logger, "reset guild donation failed", err)
		}
		row.Status = repo.DonationPending
	}
	if row == nil {
		return nil, errs.Internal(ctx, s.logger, "create guild donation failed",
			fmt.Errorf("guild donation insert returned no row: player_id=%d date=%s", playerID, date))
	}
	if row.Status == repo.DonationPaid {
		metrics.SocialGuildActionsTotal.WithLabelValues("donate", "duplicate").Inc()
		return &socialv1.DonateGuildReply{
			Duplicate: true, Gold: row.Gold, ExpGain: row.ExpGain,
			Contribution: member.Contribution, GuildLevel: guild.Level, GuildExp: guild.Exp,
			GoldBalance: s.walletGoldBalance(ctx, playerID),
		}, nil
	}
	if row.GuildID != guild.ID {
		return nil, status.Error(codes.FailedPrecondition, "guild membership changed, try again later")
	}
	if s.wallet == nil {
		return nil, status.Error(codes.Unavailable, "wallet service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err = s.wallet.Debit(callCtx, &walletv1.DebitRequest{
		PlayerId: playerID, Amount: row.Gold, BizType: guildDonateBizType, BizId: row.BizID, Currency: "gold",
	})
	cancel()
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
			_ = s.repo.UpdateGuildDonationStatus(ctx, row.ID, repo.DonationFailed)
			metrics.SocialGuildActionsTotal.WithLabelValues("donate", "insufficient").Inc()
			return nil, status.Error(codes.FailedPrecondition, "insufficient gold balance")
		}
		_ = s.repo.UpdateGuildDonationStatus(ctx, row.ID, repo.DonationFailed)
		metrics.SocialGuildActionsTotal.WithLabelValues("donate", "failed").Inc()
		return nil, status.Error(codes.Unavailable, "wallet service unavailable")
	}
	level, exp, contribution, applied, err := s.repo.CompleteGuildDonation(ctx, row, s.cfg.GuildExpPerLevel)
	if err != nil {
		// 扣款成功但入账失败：保持 pending 供重试补齐，绝不重新扣款（wallet biz_id 幂等）。
		metrics.SocialGuildActionsTotal.WithLabelValues("donate", "failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "update guild contribution failed, please retry", err)
	}
	if !applied {
		// 并发或重试请求：wallet 已幂等返回 duplicate，贡献与公会经验不再重复累加。
		metrics.SocialGuildActionsTotal.WithLabelValues("donate", "duplicate").Inc()
		return &socialv1.DonateGuildReply{
			Duplicate: true, Gold: row.Gold, ExpGain: row.ExpGain, Contribution: contribution,
			GuildLevel: level, GuildExp: exp, GoldBalance: s.walletGoldBalance(ctx, playerID),
		}, nil
	}
	metrics.SocialGuildActionsTotal.WithLabelValues("donate", "ok").Inc()
	return &socialv1.DonateGuildReply{
		Duplicate: false, Gold: row.Gold, ExpGain: row.ExpGain, Contribution: contribution,
		GuildLevel: level, GuildExp: exp, GoldBalance: s.walletGoldBalance(ctx, playerID),
	}, nil
}

// requireGuild 返回玩家公会成员与公会实体；未加入或公会不存在返回 NotFound。
func (s *Service) requireGuild(ctx context.Context, playerID int64) (*model.GuildMember, *model.Guild, error) {
	member, err := s.repo.GetGuildMember(ctx, playerID)
	if err != nil {
		return nil, nil, errs.Internal(ctx, s.logger, "query guild membership failed", err)
	}
	if member == nil {
		return nil, nil, status.Error(codes.NotFound, "not in guild")
	}
	guild, err := s.repo.GetGuild(ctx, member.GuildID)
	if err != nil {
		return nil, nil, errs.Internal(ctx, s.logger, "query guild failed", err)
	}
	if guild == nil {
		return nil, nil, status.Error(codes.NotFound, "guild not found")
	}
	return member, guild, nil
}

// requireGuildRole 校验成员角色至少达到 minRole（member < officer < leader）。
func (s *Service) requireGuildRole(ctx context.Context, playerID int64, minRole string) (*model.GuildMember, *model.Guild, error) {
	member, guild, err := s.requireGuild(ctx, playerID)
	if err != nil {
		return nil, nil, err
	}
	rank := map[string]int{guildRoleMember: 1, guildRoleOfficer: 2, guildRoleLeader: 3}
	if rank[member.Role] < rank[minRole] {
		return nil, nil, status.Error(codes.PermissionDenied, "insufficient guild role")
	}
	return member, guild, nil
}

// guildJoinError 将仓储层加入公会错误映射为稳定 gRPC 状态码。
func (s *Service) guildJoinError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, repo.ErrGuildFull):
		return status.Error(codes.FailedPrecondition, "guild is full")
	case errors.Is(err, repo.ErrAlreadyInGuild):
		return status.Error(codes.AlreadyExists, "already in guild")
	case errors.Is(err, gormNotFound()):
		return status.Error(codes.NotFound, "guild not found")
	default:
		return errs.Internal(ctx, s.logger, "join guild failed", err)
	}
}

// walletGoldBalance 查询玩家金币余额；失败降级返回 0。
func (s *Service) walletGoldBalance(ctx context.Context, playerID int64) int64 {
	if s.wallet == nil {
		return 0
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	resp, err := s.wallet.GetBalance(callCtx, &walletv1.GetBalanceRequest{PlayerId: playerID, Currency: "gold"})
	if err != nil {
		metrics.SocialDependencyDegradedTotal.WithLabelValues("wallet").Inc()
		return 0
	}
	return resp.GetBalance()
}

// guildPB 将公会模型转换为 proto。
func guildPB(g *model.Guild) *socialv1.GuildInfo {
	if g == nil {
		return nil
	}
	return &socialv1.GuildInfo{
		Id: g.ID, Name: g.Name, Notice: g.Notice, LeaderId: g.LeaderID,
		Level: g.Level, Exp: g.Exp, MemberCount: g.MemberCount, MaxMembers: g.MaxMembers,
		JoinType: g.JoinType, Status: g.Status,
		CreatedAt: g.CreatedAt.Unix(), UpdatedAt: g.UpdatedAt.Unix(),
	}
}

// guildApplicationPB 将入会申请模型转换为 proto。
func guildApplicationPB(a *model.GuildApplication) *socialv1.GuildApplicationInfo {
	if a == nil {
		return nil
	}
	return &socialv1.GuildApplicationInfo{
		Id: a.ID, GuildId: a.GuildID, PlayerId: a.PlayerID, Message: a.Message,
		Status: a.Status, CreatedAt: a.CreatedAt.Unix(), UpdatedAt: a.UpdatedAt.Unix(),
	}
}
