// Package service 实现 mail 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/mail/model"
	"ngame/internal/mail/repo"
)

// Service 实现 mail.v1.Mail 服务。
//
// 附件领取通过下游 player/inventory 发放：先原子抢占 claimed 标记，
// 再调用奖励接口；任一下游失败会回滚标记，让玩家可重试。
type Service struct {
	mailv1.UnimplementedMailServer

	repo      *repo.Repository
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	logger    *zap.Logger
}

// New 构造 mail 服务。
func New(r *repo.Repository, player playerv1.PlayerClient, inventory inventoryv1.InventoryClient, logger *zap.Logger) *Service {
	return &Service{repo: r, player: player, inventory: inventory, logger: logger}
}

// ListMails 查询玩家未过期邮件列表。
func (s *Service) ListMails(ctx context.Context, req *mailv1.ListMailsRequest) (*mailv1.ListMailsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	views, err := s.repo.ListByPlayer(ctx, req.GetPlayerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "list mails failed")
	}
	out := make([]*mailv1.MailInfo, 0, len(views))
	for _, v := range views {
		out = append(out, &mailv1.MailInfo{
			Id:        v.ID,
			Title:     v.Title,
			Content:   v.Content,
			Gold:      v.Gold,
			Diamond:   v.Diamond,
			ItemId:    v.ItemID,
			ItemCount: v.ItemCount,
			ExpireAt:  v.ExpireAt,
			Read:      v.Read,
			Claimed:   v.Claimed,
			CreatedAt: v.CreatedAt.Unix(),
		})
	}
	return &mailv1.ListMailsReply{Mails: out}, nil
}

// ReadMail 标记邮件已读。
func (s *Service) ReadMail(ctx context.Context, req *mailv1.ReadMailRequest) (*mailv1.MailReply, error) {
	if req.GetPlayerId() <= 0 || req.GetMailId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and mail_id required")
	}
	pm, _, err := s.repo.GetPlayerMail(ctx, req.GetPlayerId(), req.GetMailId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query mail failed")
	}
	if pm == nil {
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if err := s.repo.MarkRead(ctx, req.GetPlayerId(), req.GetMailId()); err != nil {
		return nil, status.Error(codes.Internal, "mark mail read failed")
	}
	return &mailv1.MailReply{Ok: true}, nil
}

// ClaimMail 领取邮件附件，发放金币/钻石到 player、道具到 inventory。
func (s *Service) ClaimMail(ctx context.Context, req *mailv1.ClaimMailRequest) (*mailv1.ClaimMailReply, error) {
	if req.GetPlayerId() <= 0 || req.GetMailId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and mail_id required")
	}
	pm, m, err := s.repo.GetPlayerMail(ctx, req.GetPlayerId(), req.GetMailId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query mail failed")
	}
	if pm == nil || m == nil {
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if pm.Claimed {
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail already claimed"}, nil
	}
	if m.ExpireAt > 0 && time.Now().Unix() > m.ExpireAt {
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail expired"}, nil
	}

	// 原子抢占，避免同一玩家并发领取两次
	got, err := s.repo.MarkClaimed(ctx, req.GetPlayerId(), req.GetMailId())
	if err != nil {
		return nil, status.Error(codes.Internal, "mark mail claimed failed")
	}
	if !got {
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail already claimed"}, nil
	}

	// 下游发放失败时回滚 claimed。注意：若 player 发放成功而 inventory 失败，
	// 回滚后重试会重复发金币；骨架阶段以可重试优先，生产应改为发放事务/幂等流水。
	if m.Gold > 0 || m.Diamond > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: req.GetPlayerId(),
			Gold:     m.Gold,
			Diamond:  m.Diamond,
		})
		cancel()
		if err != nil {
			_ = s.repo.Unclaim(ctx, req.GetPlayerId(), req.GetMailId())
			s.logger.Error("grant mail currency", zap.Int64("mail_id", m.ID), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "grant currency failed")
		}
	}
	if m.ItemID > 0 && m.ItemCount > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: req.GetPlayerId(),
			ItemId:   m.ItemID,
			Count:    m.ItemCount,
		})
		cancel()
		if err != nil {
			_ = s.repo.Unclaim(ctx, req.GetPlayerId(), req.GetMailId())
			s.logger.Error("grant mail item", zap.Int64("mail_id", m.ID), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "grant item failed")
		}
	}

	return &mailv1.ClaimMailReply{
		Ok:        true,
		Gold:      m.Gold,
		Diamond:   m.Diamond,
		ItemId:    m.ItemID,
		ItemCount: m.ItemCount,
	}, nil
}

// SendMail 创建并发送一封邮件（内部接口，也用于支付成功后的到账邮件）。
func (s *Service) SendMail(ctx context.Context, req *mailv1.SendMailRequest) (*mailv1.SendMailReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	m := &model.Mail{
		Title:     req.GetTitle(),
		Content:   req.GetContent(),
		Gold:      req.GetGold(),
		Diamond:   req.GetDiamond(),
		ItemID:    req.GetItemId(),
		ItemCount: req.GetItemCount(),
		ExpireAt:  req.GetExpireAt(),
		CreatedAt: time.Now(),
	}
	id, err := s.repo.CreateMail(ctx, req.GetPlayerId(), m)
	if err != nil {
		return nil, status.Error(codes.Internal, "send mail failed")
	}
	return &mailv1.SendMailReply{MailId: id}, nil
}
