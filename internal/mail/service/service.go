// Package service 实现 mail 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	"ngame/pkg/idgen"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

const (
	// announcementCacheTTL 是公告列表缓存时长：公告允许秒级延迟，写操作会主动失效。
	announcementCacheTTL = 30 * time.Second
	// globalMailPrefix 是缓存中全服邮件/公告的 key 前缀。
	globalMailCacheKey = "active"
)

// Service 实现 mail.v1.Mail 服务。
//
// 个人邮件附件领取采用状态机而非「抢占后回滚」：
// 金币进入 wallet 账本后不可回滚，所以金币发放成功就推进到 gold_granted，
// 道具发放失败只需重试道具步骤；每一步都用 mail:<id> 作为幂等键，
// 重复执行不会重复发金币/道具。
// 全服邮件读取时与个人邮件合并，领取状态懒写入 global_mail_claim，
// 奖励统一使用 global_mail:<id> 幂等发放。
type Service struct {
	mailv1.UnimplementedMailServer

	repo      *repo.Repository
	ids       *idgen.Snowflake
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	wallet    walletv1.WalletClient
	mq        broker.Broker
	asyncItem bool
	logger    *zap.Logger

	mailCache         *cache.Loader
	globalMailCache   *cache.Loader
	globalClaimCache  *cache.Loader
	announcementCache *cache.Loader
}

// New 构造 mail 服务。wallet 为 nil 时金币/钻石回退到 player 幂等奖励流水。
// rdb 可为 nil（仅本地缓存）；ids 为全服邮件/公告生成雪花 ID，为 nil 时使用默认节点。
func New(
	r *repo.Repository,
	ids *idgen.Snowflake,
	player playerv1.PlayerClient,
	inventory inventoryv1.InventoryClient,
	wallet walletv1.WalletClient,
	mq broker.Broker,
	rdb redis.UniversalClient,
	cacheCfg config.CacheConfig,
	mailCfg config.MailConfig,
	logger *zap.Logger,
) *Service {
	if ids == nil {
		ids = idgen.NewSnowflake(0)
	}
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
		ids:       ids,
		player:    player,
		inventory: inventory,
		wallet:    wallet,
		mq:        mq,
		asyncItem: mailCfg.AsyncItemGrant,
		logger:    logger,
		// 个人邮件列表按玩家缓存；全服邮件定义全局共享一份，创建后失效即可对所有玩家生效。
		mailCache:         cache.NewLoader(local, rdb, "mail:list:", ttl),
		globalMailCache:   cache.NewLoader(local, rdb, "mail:global:", ttl),
		globalClaimCache:  cache.NewLoader(local, rdb, "mail:claim:", ttl),
		announcementCache: cache.NewLoader(local, rdb, "announcement:", announcementCacheTTL),
	}
}

// ListMails 查询玩家邮件列表：个人邮件与当前有效全服邮件按创建时间倒序合并。
//
// 个人邮件列表、全服邮件定义与玩家全服领取状态分别走两级缓存，
// 任一写操作只失效对应缓存，避免每次读请求回源数据库。
func (s *Service) ListMails(ctx context.Context, req *mailv1.ListMailsRequest) (*mailv1.ListMailsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	region := strings.TrimSpace(req.GetRegion())
	key := strconv.FormatInt(playerID, 10)

	var personal []*mailv1.MailInfo
	if _, err := s.mailCache.GetOrLoadJSON(ctx, key, &personal,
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
		}); err != nil {
		return nil, status.Error(codes.Internal, "list mails failed")
	}

	now := time.Now()
	var globalMails []model.GlobalMail
	if _, err := s.globalMailCache.GetOrLoadJSON(ctx, globalMailCacheKey, &globalMails,
		func(ctx context.Context) (any, bool, error) {
			rows, err := s.repo.ListActiveGlobalMails(ctx, now.Unix())
			if err != nil {
				return nil, false, err
			}
			return rows, true, nil
		}); err != nil {
		return nil, status.Error(codes.Internal, "list global mails failed")
	}

	var claims []model.GlobalMailClaim
	if _, err := s.globalClaimCache.GetOrLoadJSON(ctx, key, &claims,
		func(ctx context.Context) (any, bool, error) {
			rows, err := s.repo.ListGlobalClaims(ctx, playerID)
			if err != nil {
				return nil, false, err
			}
			return rows, true, nil
		}); err != nil {
		return nil, status.Error(codes.Internal, "list global mail claims failed")
	}
	claimByMail := make(map[int64]model.GlobalMailClaim, len(claims))
	for _, c := range claims {
		claimByMail[c.GlobalMailID] = c
	}

	out := make([]*mailv1.MailInfo, 0, len(personal)+len(globalMails))
	out = append(out, personal...)
	for i := range globalMails {
		m := &globalMails[i]
		if !globalMailVisible(m, now, region) {
			continue
		}
		rw, err := reward.Parse(m.RewardJSON)
		if err != nil {
			// 单条配置损坏不应拖垮整个邮件列表，记录错误后跳过展示。
			s.logger.Error("invalid global mail reward", zap.Int64("global_mail_id", m.ID), zap.Error(err))
			continue
		}
		claim := claimByMail[m.ID]
		claimed := claim.Status == model.GlobalClaimCompleted || claim.ClaimedAt > 0
		info := &mailv1.MailInfo{
			Id:        m.ID,
			Title:     m.Title,
			Content:   m.Content,
			Gold:      rw.Gold,
			Diamond:   rw.Diamond,
			Exp:       rw.Exp,
			ExpireAt:  m.ExpireAt,
			Read:      claim.Read,
			Claimed:   claimed,
			CreatedAt: m.CreatedAt.Unix(),
			Items:     toMailItems(rw),
			IsGlobal:  true,
		}
		if len(rw.Items) == 1 {
			info.ItemId = rw.Items[0].ItemID
			info.ItemCount = rw.Items[0].Count
		}
		out = append(out, info)
	}
	// 统一按 created_at 倒序，时间相同按 ID 倒序保证顺序稳定。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].GetCreatedAt() != out[j].GetCreatedAt() {
			return out[i].GetCreatedAt() > out[j].GetCreatedAt()
		}
		return out[i].GetId() > out[j].GetId()
	})
	return &mailv1.ListMailsReply{Mails: out}, nil
}

// ReadMail 标记邮件已读；先查个人邮件，不存在再尝试全服邮件。
func (s *Service) ReadMail(ctx context.Context, req *mailv1.ReadMailRequest) (*mailv1.MailReply, error) {
	if req.GetPlayerId() <= 0 || req.GetMailId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and mail_id required")
	}
	playerID, mailID := req.GetPlayerId(), req.GetMailId()
	pm, _, err := s.repo.GetPlayerMail(ctx, playerID, mailID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query mail failed")
	}
	if pm != nil {
		if err := s.repo.MarkRead(ctx, playerID, mailID); err != nil {
			return nil, status.Error(codes.Internal, "mark mail read failed")
		}
		s.invalidate(ctx, playerID)
		return &mailv1.MailReply{Ok: true}, nil
	}
	m, err := s.repo.GetGlobalMail(ctx, mailID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query global mail failed")
	}
	if m == nil || !globalMailReadable(m, time.Now(), req.GetRegion()) {
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if err := s.repo.MarkGlobalMailRead(ctx, playerID, mailID, time.Now()); err != nil {
		return nil, status.Error(codes.Internal, "mark global mail read failed")
	}
	s.invalidateGlobalClaims(ctx, playerID)
	return &mailv1.MailReply{Ok: true}, nil
}

// ClaimMail 领取邮件附件；先查个人邮件，不存在再尝试全服邮件。
//
// 个人邮件流程：unclaimed → claiming → gold_granted → completed。
// 全服邮件流程：unclaimed → claiming → completed，奖励按 reward_json 解析，
// 使用 biz_id=global_mail:{id} 幂等发放，中途失败可由玩家重试补齐。
func (s *Service) ClaimMail(ctx context.Context, req *mailv1.ClaimMailRequest) (*mailv1.ClaimMailReply, error) {
	if req.GetPlayerId() <= 0 || req.GetMailId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and mail_id required")
	}
	playerID, mailID := req.GetPlayerId(), req.GetMailId()
	pm, m, err := s.repo.GetPlayerMail(ctx, playerID, mailID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query mail failed")
	}
	if pm != nil && m != nil {
		return s.claimPersonalMail(ctx, playerID, pm, m)
	}
	return s.claimGlobalMail(ctx, playerID, mailID, req.GetRegion())
}

// claimPersonalMail 执行个人邮件领取状态机。
func (s *Service) claimPersonalMail(ctx context.Context, playerID int64, pm *model.PlayerMail, m *model.Mail) (*mailv1.ClaimMailReply, error) {
	mailID := m.ID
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
	// 个人邮件领取不改变全服领取状态，但仍共用 invalidate 清理玩家邮件缓存。
	s.invalidate(ctx, playerID)

	return &mailv1.ClaimMailReply{
		Ok:        true,
		Gold:      m.Gold,
		Diamond:   m.Diamond,
		ItemId:    m.ItemID,
		ItemCount: m.ItemCount,
	}, nil
}

// claimGlobalMail 执行全服邮件领取：懒创建 global_mail_claim 并按 reward_json 发奖。
func (s *Service) claimGlobalMail(ctx context.Context, playerID, mailID int64, region string) (*mailv1.ClaimMailReply, error) {
	m, err := s.repo.GetGlobalMail(ctx, mailID)
	if err != nil {
		metrics.GlobalMailClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "query global mail failed")
	}
	now := time.Now()
	// 未生效/已下线/非目标 Region 的邮件对外不可见，统一按不存在处理，避免探测。
	if m == nil || m.Status != model.GlobalMailActive ||
		(m.StartAt > 0 && now.Unix() < m.StartAt) ||
		!regionMatches(m.TargetRegion, region) {
		metrics.GlobalMailClaimTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if m.ExpireAt > 0 && now.Unix() >= m.ExpireAt {
		metrics.GlobalMailClaimTotal.WithLabelValues("rejected").Inc()
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail expired"}, nil
	}
	rw, err := reward.Parse(m.RewardJSON)
	if err != nil {
		s.logger.Error("invalid global mail reward", zap.Int64("global_mail_id", m.ID), zap.Error(err))
		metrics.GlobalMailClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "invalid reward config")
	}

	claimStatus, err := s.repo.StartGlobalClaim(ctx, playerID, mailID)
	if err != nil {
		metrics.GlobalMailClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "start global claim failed")
	}
	if claimStatus == "" {
		metrics.GlobalMailClaimTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.NotFound, "mail not found")
	}
	if claimStatus == model.GlobalClaimCompleted {
		metrics.GlobalMailClaimTotal.WithLabelValues("duplicate").Inc()
		return &mailv1.ClaimMailReply{Ok: false, Reason: "mail already claimed"}, nil
	}

	bizID := fmt.Sprintf("global_mail:%d", m.ID)
	if err := s.grantGlobalReward(ctx, playerID, bizID, rw); err != nil {
		s.logger.Error("grant global mail reward",
			zap.Int64("player_id", playerID),
			zap.Int64("global_mail_id", m.ID),
			zap.Error(err))
		// 失败时清理领取状态缓存，避免列表短暂显示旧状态。
		s.invalidateGlobalClaims(ctx, playerID)
		metrics.GlobalMailClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant reward failed")
	}
	if err := s.repo.CompleteGlobalClaim(ctx, playerID, mailID, time.Now()); err != nil {
		metrics.GlobalMailClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "complete global claim failed")
	}
	s.invalidateGlobalClaims(ctx, playerID)
	metrics.GlobalMailClaimTotal.WithLabelValues("ok").Inc()

	reply := &mailv1.ClaimMailReply{
		Ok:      true,
		Gold:    rw.Gold,
		Diamond: rw.Diamond,
		Exp:     rw.Exp,
		Items:   toMailItems(rw),
	}
	if len(rw.Items) == 1 {
		reply.ItemId = rw.Items[0].ItemID
		reply.ItemCount = rw.Items[0].Count
	}
	return reply, nil
}

// grantGlobalReward 按统一 biz_id 幂等发放全服邮件奖励：金币/钻石走 wallet 账本，
// 经验走 reward_ledger，道具走 inventory 流水或异步事件；任一步失败可由重试补齐。
func (s *Service) grantGlobalReward(ctx context.Context, playerID int64, bizID string, rw *reward.Reward) error {
	if rw == nil || rw.IsEmpty() {
		return nil
	}
	if s.wallet != nil {
		if rw.Gold > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Gold, BizType: "global_mail_claim", BizId: bizID, Currency: "gold",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit gold: %w", err)
			}
		}
		if rw.Diamond > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Diamond, BizType: "global_mail_claim", BizId: bizID, Currency: "diamond",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit diamond: %w", err)
			}
		}
	} else {
		if rw.Gold > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
				PlayerId: playerID, Gold: rw.Gold, BizId: bizID + ":gold",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("grant gold: %w", err)
			}
		}
		if rw.Diamond > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
				PlayerId: playerID, Diamond: rw.Diamond, BizId: bizID + ":diamond",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("grant diamond: %w", err)
			}
		}
	}
	if rw.Exp > 0 {
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: playerID, Exp: rw.Exp, BizId: bizID + ":exp",
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant exp: %w", err)
		}
	}
	for _, it := range rw.Items {
		itemBizID := fmt.Sprintf("%s:item:%d", bizID, it.ItemID)
		if s.asyncItem && s.mq != nil {
			payload, err := json.Marshal(event.InventoryGrantRequested{
				PlayerID: playerID,
				ItemID:   it.ItemID,
				Count:    it.Count,
				BizID:    itemBizID,
			})
			if err != nil {
				return fmt.Errorf("encode item grant: %w", err)
			}
			if err := s.mq.Publish(ctx, event.SubjectInventoryGrantRequested, strconv.FormatInt(playerID, 10), payload); err != nil {
				return fmt.Errorf("request item grant %d: %w", it.ItemID, err)
			}
			continue
		}
		if s.inventory == nil {
			return fmt.Errorf("inventory client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: playerID,
			ItemId:   it.ItemID,
			Count:    it.Count,
			BizId:    itemBizID,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	return nil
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

// ListAnnouncements 公开查询当前生效公告，按渠道过滤并走两级缓存（TTL 30s）。
func (s *Service) ListAnnouncements(ctx context.Context, req *mailv1.ListAnnouncementsRequest) (*mailv1.ListAnnouncementsReply, error) {
	var rows []model.Announcement
	if _, err := s.announcementCache.GetOrLoadJSON(ctx, globalMailCacheKey, &rows,
		func(ctx context.Context) (any, bool, error) {
			list, err := s.repo.ListActiveAnnouncements(ctx, time.Now().Unix())
			if err != nil {
				return nil, false, err
			}
			return list, true, nil
		}); err != nil {
		metrics.AnnouncementListTotal.WithLabelValues("failed").Inc()
		s.logger.Error("list announcements", zap.Error(err))
		return nil, status.Error(codes.Internal, "list announcements failed")
	}
	channel := strings.ToLower(strings.TrimSpace(req.GetChannel()))
	out := make([]*mailv1.AnnouncementInfo, 0, len(rows))
	for _, a := range rows {
		// 不指定渠道时返回全部；指定渠道时包含通用/all 与匹配渠道的公告。
		if channel != "" && channel != "all" {
			ac := strings.ToLower(strings.TrimSpace(a.Channel))
			if ac != "" && ac != "all" && ac != channel {
				continue
			}
		}
		out = append(out, &mailv1.AnnouncementInfo{
			Id:        a.ID,
			Title:     a.Title,
			Content:   a.Content,
			StartAt:   a.StartAt,
			EndAt:     a.EndAt,
			Pinned:    a.Pinned,
			Channel:   a.Channel,
			SortOrder: a.SortOrder,
			CreatedAt: a.CreatedAt.Unix(),
		})
	}
	metrics.AnnouncementListTotal.WithLabelValues("ok").Inc()
	return &mailv1.ListAnnouncementsReply{Announcements: out}, nil
}

// CreateGlobalMail 管理端创建全服邮件；创建后立即失效全服邮件列表缓存。
func (s *Service) CreateGlobalMail(ctx context.Context, req *mailv1.CreateGlobalMailRequest) (*mailv1.CreateGlobalMailReply, error) {
	title := strings.TrimSpace(req.GetTitle())
	if title == "" || utf8.RuneCountInString(title) > 128 {
		return nil, status.Error(codes.InvalidArgument, "title required and at most 128 chars")
	}
	if _, err := reward.Parse(req.GetRewardJson()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid reward_json")
	}
	start, expire := req.GetStartAt(), req.GetExpireAt()
	if start < 0 || expire < 0 {
		return nil, status.Error(codes.InvalidArgument, "start_at and expire_at must be non-negative")
	}
	if start > 0 && expire > 0 && expire <= start {
		return nil, status.Error(codes.InvalidArgument, "expire_at must be after start_at")
	}
	m := &model.GlobalMail{
		ID:           s.ids.Next(),
		Title:        title,
		Content:      req.GetContent(),
		RewardJSON:   req.GetRewardJson(),
		StartAt:      start,
		ExpireAt:     expire,
		TargetRegion: strings.TrimSpace(req.GetTargetRegion()),
		Status:       model.GlobalMailActive,
		CreatedAt:    time.Now(),
	}
	if err := s.repo.CreateGlobalMail(ctx, m); err != nil {
		s.logger.Error("create global mail", zap.Error(err))
		return nil, status.Error(codes.Internal, "create global mail failed")
	}
	if err := s.globalMailCache.Invalidate(ctx, globalMailCacheKey); err != nil {
		s.logger.Warn("invalidate global mail cache", zap.Error(err))
	}
	s.logger.Info("global mail created",
		zap.Int64("global_mail_id", m.ID),
		zap.String("title", m.Title),
		zap.String("target_region", m.TargetRegion))
	return &mailv1.CreateGlobalMailReply{Id: m.ID}, nil
}

// CreateAnnouncement 管理端创建公告；创建后失效公告缓存。
func (s *Service) CreateAnnouncement(ctx context.Context, req *mailv1.CreateAnnouncementRequest) (*mailv1.CreateAnnouncementReply, error) {
	title := strings.TrimSpace(req.GetTitle())
	if title == "" || utf8.RuneCountInString(title) > 128 {
		return nil, status.Error(codes.InvalidArgument, "title required and at most 128 chars")
	}
	start, end := req.GetStartAt(), req.GetEndAt()
	if start < 0 || end < 0 {
		return nil, status.Error(codes.InvalidArgument, "start_at and end_at must be non-negative")
	}
	if start > 0 && end > 0 && end <= start {
		return nil, status.Error(codes.InvalidArgument, "end_at must be after start_at")
	}
	channel := strings.ToLower(strings.TrimSpace(req.GetChannel()))
	if channel == "" {
		channel = "all"
	}
	if utf8.RuneCountInString(channel) > 32 {
		return nil, status.Error(codes.InvalidArgument, "channel too long")
	}
	a := &model.Announcement{
		ID:        s.ids.Next(),
		Title:     title,
		Content:   req.GetContent(),
		StartAt:   start,
		EndAt:     end,
		Pinned:    req.GetPinned(),
		Channel:   channel,
		SortOrder: req.GetSortOrder(),
		Status:    model.AnnouncementActive,
		CreatedAt: time.Now(),
	}
	if err := s.repo.CreateAnnouncement(ctx, a); err != nil {
		s.logger.Error("create announcement", zap.Error(err))
		return nil, status.Error(codes.Internal, "create announcement failed")
	}
	if err := s.announcementCache.Invalidate(ctx, globalMailCacheKey); err != nil {
		s.logger.Warn("invalidate announcement cache", zap.Error(err))
	}
	s.logger.Info("announcement created",
		zap.Int64("announcement_id", a.ID),
		zap.String("title", a.Title),
		zap.String("channel", a.Channel))
	return &mailv1.CreateAnnouncementReply{Id: a.ID}, nil
}

// globalMailVisible 判断全服邮件是否对当前时间与 Region 玩家可见。
func globalMailVisible(m *model.GlobalMail, now time.Time, region string) bool {
	if m == nil || m.Status != model.GlobalMailActive {
		return false
	}
	ts := now.Unix()
	if m.StartAt > 0 && ts < m.StartAt {
		return false
	}
	if m.ExpireAt > 0 && ts >= m.ExpireAt {
		return false
	}
	return regionMatches(m.TargetRegion, region)
}

// globalMailReadable 用于已读操作：与列表可见性保持一致，过期邮件视为不存在。
func globalMailReadable(m *model.GlobalMail, now time.Time, region string) bool {
	return globalMailVisible(m, now, region)
}

// regionMatches 判断邮件目标 Region 是否覆盖当前玩家；空与 all 表示全服。
func regionMatches(target, region string) bool {
	target = strings.TrimSpace(target)
	if target == "" || strings.EqualFold(target, "all") {
		return true
	}
	return strings.EqualFold(target, strings.TrimSpace(region))
}

// toMailItems 把奖励道具转换为 proto 列表。
func toMailItems(rw *reward.Reward) []*mailv1.MailItem {
	if rw == nil || len(rw.Items) == 0 {
		return nil
	}
	out := make([]*mailv1.MailItem, 0, len(rw.Items))
	for _, it := range rw.Items {
		out = append(out, &mailv1.MailItem{ItemId: it.ItemID, Count: it.Count})
	}
	return out
}

// invalidate 清理玩家个人邮件列表缓存。
func (s *Service) invalidate(ctx context.Context, playerID int64) {
	if err := s.mailCache.Invalidate(ctx, strconv.FormatInt(playerID, 10)); err != nil {
		s.logger.Warn("invalidate mail cache", zap.Int64("player_id", playerID), zap.Error(err))
	}
}

// invalidateGlobalClaims 清理玩家全服邮件领取/已读状态缓存。
func (s *Service) invalidateGlobalClaims(ctx context.Context, playerID int64) {
	if err := s.globalClaimCache.Invalidate(ctx, strconv.FormatInt(playerID, 10)); err != nil {
		s.logger.Warn("invalidate global mail claim cache", zap.Int64("player_id", playerID), zap.Error(err))
	}
}
