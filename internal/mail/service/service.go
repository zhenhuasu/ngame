// Package service 实现 mail 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/mail/model"
	"ngame/internal/mail/repo"
	"ngame/pkg/broker"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
)

// Service 实现 mail.v1.Mail 服务。
//
// 附件领取采用状态机而非「抢占后回滚」：
// 金币进入 wallet 账本后不可回滚，所以金币发放成功就推进到 gold_granted，
// 道具发放失败只需重试道具步骤；每一步都用 mail:<id> 作为幂等键，
// 重复执行不会重复发金币/道具。
type Service struct {
	mailv1.UnimplementedMailServer

	repo      *repo.Repository
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	wallet    walletv1.WalletClient
	mq        broker.Broker
	asyncItem bool
	logger    *zap.Logger
	mailCache *cache.Loader
}

// New 构造 mail 服务。wallet 为 nil 时金币回退到 player 幂等奖励流水。
func New(
	r *repo.Repository,
	player playerv1.PlayerClient,
	inventory inventoryv1.InventoryClient,
	wallet walletv1.WalletClient,
	mq broker.Broker,
	rdb redis.UniversalClient,
	cacheCfg config.CacheConfig,
	mailCfg config.MailConfig,
	logger *zap.Logger,
) *Service {
	ttl := time.Duration(cacheCfg.MailTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Second
	}
	localTTL := time.Duration(cacheCfg.LocalTTLSeconds) * time.Second
	if localTTL <= 0 {
		localTTL = time.Second
	}
	local := cache.NewLocal(50000, localTTL)
	return &Service{
		repo:      r,
		player:    player,
		inventory: inventory,
		wallet:    wallet,
		mq:        mq,
		asyncItem: mailCfg.AsyncItemGrant,
		logger:    logger,
		mailCache: cache.NewLoader(local, rdb, "mail:list:", ttl),
	}
}

// ListMails 查询玩家未过期邮件列表（两级缓存，允许秒级最终一致）。
func (s *Service) ListMails(ctx context.Context, req *mailv1.ListMailsRequest) (*mailv1.ListMailsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	var mails []*mailv1.MailInfo
	_, err := s.mailCache.GetOrLoadJSON(ctx, strconv.FormatInt(playerID, 10), &mails,
		func(ctx context.Context) (any, bool, error) {
			views, err := s.repo.ListByPlayer(ctx, playerID)
			if err != nil {
				return nil, false, err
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
			return out, true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, "list mails failed")
	}
	return &mailv1.ListMailsReply{Mails: mails}, nil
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
	s.invalidate(ctx, req.GetPlayerId())
	return &mailv1.MailReply{Ok: true}, nil
}

// ClaimMail 领取邮件附件。
//
// 流程：unclaimed → claiming → gold_granted → completed。
// 金币通过 wallet 账本入账（biz_type=mail_claim），钻石通过 player 幂等奖励流水，
// 道具通过 inventory 幂等流水发放；任一步失败都保留状态，玩家重试即可继续。
func (s *Service) ClaimMail(ctx context.Context, req *mailv1.ClaimMailRequest) (*mailv1.ClaimMailReply, error) {
	if req.GetPlayerId() <= 0 || req.GetMailId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and mail_id required")
	}
	playerID, mailID := req.GetPlayerId(), req.GetMailId()
	pm, m, err := s.repo.GetPlayerMail(ctx, playerID, mailID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query mail failed")
	}
	if pm == nil || m == nil {
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if m.ExpireAt > 0 && time.Now().Unix() > m.ExpireAt {
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail expired"}, nil
	}

	claimStatus, err := s.repo.StartClaim(ctx, playerID, mailID)
	if err != nil {
		return nil, status.Error(codes.Internal, "start claim failed")
	}
	if claimStatus == "" {
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if claimStatus == model.MailCompleted {
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail already claimed"}, nil
	}

	bizID := fmt.Sprintf("mail:%d", m.ID)
	if m.Gold > 0 {
		if err := s.grantGold(ctx, playerID, m, bizID); err != nil {
			s.logger.Error("grant mail gold", zap.Int64("mail_id", m.ID), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "grant gold failed")
		}
	}
	// 金币（或无需发金币时的前置步骤）完成后推进状态，便于失败重试跳过已成功步骤
	if claimStatus == model.MailClaiming {
		if err := s.repo.SetStatus(ctx, playerID, mailID, model.MailGoldGranted); err != nil {
			return nil, status.Error(codes.Internal, "update mail status failed")
		}
	}

	if m.Diamond > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: playerID,
			Diamond:  m.Diamond,
			BizId:    bizID + ":diamond",
		})
		cancel()
		if err != nil {
			s.logger.Error("grant mail diamond", zap.Int64("mail_id", m.ID), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "grant diamond failed")
		}
	}

	if m.ItemID > 0 && m.ItemCount > 0 {
		if s.asyncItem && s.mq != nil {
			// 最终一致写链路：发送道具发放事件，由 inventory 消费端按 biz_id 幂等落库。
			// 发布失败时保留 gold_granted 状态，玩家重试会重新发布且不会重复发放。
			payload, err := json.Marshal(event.InventoryGrantRequested{
				PlayerID: playerID,
				ItemID:   m.ItemID,
				Count:    m.ItemCount,
				BizID:    bizID,
			})
			if err != nil {
				return nil, status.Error(codes.Internal, "encode item grant failed")
			}
			if err := s.mq.Publish(ctx, event.SubjectInventoryGrantRequested, strconv.FormatInt(playerID, 10), payload); err != nil {
				s.logger.Error("request async mail item grant", zap.Int64("mail_id", m.ID), zap.Error(err))
				return nil, status.Error(codes.Unavailable, "request item grant failed")
			}
		} else {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
				PlayerId: playerID,
				ItemId:   m.ItemID,
				Count:    m.ItemCount,
				BizId:    bizID,
			})
			cancel()
			if err != nil {
				s.logger.Error("grant mail item", zap.Int64("mail_id", m.ID), zap.Error(err))
				return nil, status.Error(codes.Unavailable, "grant item failed")
			}
		}
	}

	if err := s.repo.SetStatus(ctx, playerID, mailID, model.MailCompleted); err != nil {
		return nil, status.Error(codes.Internal, "complete mail claim failed")
	}
	s.invalidate(ctx, playerID)

	return &mailv1.ClaimMailReply{
		Ok:        true,
		Gold:      m.Gold,
		Diamond:   m.Diamond,
		ItemId:    m.ItemID,
		ItemCount: m.ItemCount,
	}, nil
}

// grantGold 通过 wallet 账本发金币；wallet 未配置时回退到 player 幂等奖励流水。
func (s *Service) grantGold(ctx context.Context, playerID int64, m *model.Mail, bizID string) error {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if s.wallet != nil {
		_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
			PlayerId: playerID,
			Amount:   m.Gold,
			BizType:  "mail_claim",
			BizId:    bizID,
		})
		return err
	}
	_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
		PlayerId: playerID,
		Gold:     m.Gold,
		BizId:    bizID + ":gold",
	})
	return err
}

// SendMail 创建并发送一封邮件（内部接口，也用于支付成功后的到账邮件）。
// biz_id 非空时保证同一业务事件只发一封邮件。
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
	if bizID := req.GetBizId(); bizID != "" {
		m.BizID = &bizID
	}
	id, err := s.repo.CreateMail(ctx, req.GetPlayerId(), m)
	if err != nil {
		s.logger.Error("send mail",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "send mail failed")
	}
	s.invalidate(ctx, req.GetPlayerId())
	return &mailv1.SendMailReply{MailId: id}, nil
}

// invalidate 清理邮件列表缓存。
func (s *Service) invalidate(ctx context.Context, playerID int64) {
	if err := s.mailCache.Invalidate(ctx, strconv.FormatInt(playerID, 10)); err != nil {
		s.logger.Warn("invalidate mail cache", zap.Int64("player_id", playerID), zap.Error(err))
	}
}
