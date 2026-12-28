// Package service 实现 admin.v1.Admin 服务：玩家总览聚合、GM 写操作编排与审计落库。
package service

import (
	"context"
	"sort"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
	"ngame/pkg/reward"
)

const (
	// defaultListLimit 是总览与审计查询的默认条数。
	defaultListLimit = 20
	// maxListLimit 是列表查询上限，避免单次管理端查询拉取过多历史数据。
	maxListLimit = 100
	// maxGrantAmount 限制单次 GM 发奖的单项数值上限，防止误操作写入极端金额或溢出。
	maxGrantAmount int64 = 1_000_000_000
	// maxRewardItems 限制单次发奖的道具条目数。
	maxRewardItems = 100
)

// Service 实现 admin.v1.Admin；领域写操作通过下游 gRPC 客户端完成，审计写 global 库。
type Service struct {
	adminv1.UnimplementedAdminServer

	repo      *repo.Repository
	account   accountv1.AccountClient
	player    playerv1.PlayerClient
	wallet    walletv1.WalletClient
	mail      mailv1.MailClient
	inventory inventoryv1.InventoryClient
	shop      shopv1.ShopClient
	payment   paymentv1.PaymentClient
	cfgAdmin  configv1.ConfigAdminClient
	policy    adminPolicy
	logger    *zap.Logger
}

// New 构造 admin 服务。下游客户端由 main 通过 etcd 发现装配；日志为空时回退 no-op。
func New(r *repo.Repository, account accountv1.AccountClient, player playerv1.PlayerClient,
	wallet walletv1.WalletClient, mail mailv1.MailClient, inventory inventoryv1.InventoryClient,
	logger *zap.Logger, opts ...Option) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	options := &Options{Policy: defaultPolicy()}
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	return &Service{
		repo:      r,
		account:   account,
		player:    player,
		wallet:    wallet,
		mail:      mail,
		inventory: inventory,
		shop:      options.Shop,
		payment:   options.Payment,
		cfgAdmin:  options.Config,
		policy:    options.Policy,
		logger:    logger,
	}
}

// GetPlayerOverview 聚合返回玩家账号、资料、进度、资产、邮件、订单与风控事件。
//
// 仅做只读查询；每个分片表查询都带 player_id，账号不存在返回 NotFound 避免误判为空玩家。
func (s *Service) GetPlayerOverview(ctx context.Context, req *adminv1.GetPlayerOverviewRequest) (*adminv1.PlayerOverviewReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permPlayerRead); err != nil {
		return nil, err
	}
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	limit := normalizeLimit(req.GetLimit())
	data, err := s.repo.Overview(ctx, playerID, limit)
	if err != nil {
		s.logger.Error("query player overview", zap.Int64("player_id", playerID), zap.Error(err))
		return nil, status.Error(codes.Internal, "query player overview failed")
	}
	if data.Account == nil {
		return nil, status.Error(codes.NotFound, "account not found")
	}

	reply := &adminv1.PlayerOverviewReply{
		PlayerId: playerID,
		Account: &adminv1.AccountState{
			PlayerId:       playerID,
			Status:         int32(data.Account.Status),
			SessionVersion: normalizeSessionVersion(data.Account.SessionVersion),
			MuteUntil:      data.Account.MuteUntil,
			Exists:         true,
		},
		GoldBalance:    data.GoldBalance,
		DiamondBalance: data.DiamondBal,
	}
	if p := data.Profile; p != nil {
		reply.Profile = &adminv1.PlayerProfileInfo{
			PlayerId:  p.ID,
			Nickname:  p.Nickname,
			Avatar:    p.Avatar,
			Level:     p.Level,
			Exp:       p.Exp,
			Gold:      p.Gold,
			Diamond:   p.Diamond,
			CreatedAt: unixOrZero(p.CreatedAt),
			UpdatedAt: unixOrZero(p.UpdatedAt),
		}
	}
	for _, p := range data.StageProgress {
		reply.StageProgress = append(reply.StageProgress, &adminv1.StageProgressInfo{
			StageId:   p.StageID,
			Stars:     p.Stars,
			BestTicks: p.BestTicks,
			UpdatedAt: unixOrZero(p.UpdatedAt),
		})
	}
	for _, c := range data.RewardClaims {
		reply.RewardClaims = append(reply.RewardClaims, &adminv1.StageRewardClaimInfo{
			Id:        c.ID,
			StageId:   c.StageID,
			ClaimType: c.ClaimType,
			BizId:     c.BizID,
			CreatedAt: unixOrZero(c.CreatedAt),
		})
	}
	for _, it := range data.Items {
		reply.Items = append(reply.Items, &adminv1.ItemStackInfo{ItemId: it.ItemID, Count: it.Count})
	}
	for _, t := range data.Towers {
		reply.Towers = append(reply.Towers, &adminv1.TowerInfo{TowerId: t.TowerID, Level: t.Level})
	}
	reply.GoldLedger = ledgerEntries(data.GoldLedger)
	reply.DiamondLedger = ledgerEntries(data.DiamondLedger)
	reply.Mails = mergeMails(data.Mails, data.GlobalMails, limit)
	for _, o := range data.ShopOrders {
		reply.ShopOrders = append(reply.ShopOrders, &adminv1.ShopOrderInfo{
			OrderId:    o.ID,
			BizId:      o.BizID,
			ProductId:  o.ProductID,
			Currency:   o.Currency,
			Price:      o.Price,
			RewardJson: o.RewardJSON,
			Status:     o.Status,
			Reason:     o.Reason,
			RetryCount: o.RetryCount,
			CreatedAt:  unixOrZero(o.CreatedAt),
			UpdatedAt:  unixOrZero(o.UpdatedAt),
		})
	}
	for _, o := range data.PaymentOrders {
		reply.PaymentOrders = append(reply.PaymentOrders, &adminv1.PaymentOrderInfo{
			OrderId:   o.ID,
			ProductId: o.ProductID,
			Amount:    o.Amount,
			Gold:      o.Gold,
			ItemId:    o.ItemID,
			ItemCount: o.ItemCount,
			Status:    o.Status,
			Channel:   o.Channel,
			PaidAt:    o.PaidAt,
			CreatedAt: unixOrZero(o.CreatedAt),
			UpdatedAt: unixOrZero(o.UpdatedAt),
		})
	}
	for _, e := range data.RiskEvents {
		reply.RiskEvents = append(reply.RiskEvents, &adminv1.RiskEventInfo{
			Id:        e.ID,
			EventType: e.EventType,
			BattleId:  e.BattleID,
			Severity:  e.Severity,
			Detail:    e.Detail,
			CreatedAt: unixOrZero(e.CreatedAt),
		})
	}
	return reply, nil
}

// ledgerEntries 将账本流水投影转换为 proto 结构。
func ledgerEntries(rows []model.LedgerRead) []*adminv1.LedgerEntry {
	out := make([]*adminv1.LedgerEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, &adminv1.LedgerEntry{
			Id:           r.ID,
			BizType:      r.BizType,
			BizId:        r.BizID,
			Amount:       r.Amount,
			BalanceAfter: r.BalanceAfter,
			CreatedAt:    unixOrZero(r.CreatedAt),
		})
	}
	return out
}

// mergeMails 合并个人邮件与全服邮件领取记录，按创建时间与 ID 倒序后截断到 limit。
func mergeMails(personal []model.MailRead, global []repo.GlobalMailView, limit int) []*adminv1.MailInfo {
	out := make([]*adminv1.MailInfo, 0, len(personal)+len(global))
	for _, m := range personal {
		out = append(out, &adminv1.MailInfo{
			Id:        m.ID,
			Title:     m.Title,
			Gold:      m.Gold,
			Diamond:   m.Diamond,
			ItemId:    m.ItemID,
			ItemCount: m.ItemCount,
			ExpireAt:  m.ExpireAt,
			Read:      m.Read,
			Claimed:   m.Claimed,
			Status:    m.Status,
			CreatedAt: unixOrZero(m.CreatedAt),
		})
	}
	for _, g := range global {
		rw := &reward.Reward{}
		// 全服邮件奖励 JSON 损坏时仍展示邮件，避免单条坏配置阻断整个玩家总览。
		if parsed, err := reward.Parse(g.Mail.RewardJSON); err == nil {
			rw = parsed
		}
		info := &adminv1.MailInfo{
			Id:        g.Mail.ID,
			Title:     g.Mail.Title,
			Gold:      rw.Gold,
			Diamond:   rw.Diamond,
			ExpireAt:  g.Mail.ExpireAt,
			Read:      g.Claim.Read,
			Claimed:   g.Claim.Status == "completed" || g.Claim.ClaimedAt > 0,
			Status:    g.Claim.Status,
			CreatedAt: unixOrZero(g.Mail.CreatedAt),
			IsGlobal:  true,
		}
		if len(rw.Items) > 0 {
			info.ItemId = rw.Items[0].ItemID
			info.ItemCount = rw.Items[0].Count
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].GetCreatedAt() != out[j].GetCreatedAt() {
			return out[i].GetCreatedAt() > out[j].GetCreatedAt()
		}
		return out[i].GetId() > out[j].GetId()
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// normalizeLimit 统一列表条数：<=0 使用默认值，超过上限截断到 100。
func normalizeLimit(limit int32) int {
	if limit <= 0 {
		return defaultListLimit
	}
	if limit > maxListLimit {
		return maxListLimit
	}
	return int(limit)
}

// normalizeSessionVersion 兼容旧库 session_version<=0 按 1 处理。
func normalizeSessionVersion(v int64) int64 {
	if v <= 0 {
		return 1
	}
	return v
}

// unixOrZero 将时间转为 Unix 秒，零值时间返回 0 避免序列化成公元前时间戳。
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
