// Package service 实现 inventory 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/inventory/repo"
	"ngame/pkg/cache"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// 背包/防御塔属于允许秒级最终一致的数据，使用本地 + Redis 两级缓存。
const cacheTTL = 60 * time.Second

var (
	errInsufficientCharge = errors.New("insufficient charge resource")
	errUnsupportedCharge  = errors.New("unsupported charge currency")
)

// Service 实现 inventory.v1.Inventory 服务。
//
// 读路径走两级缓存与 singleflight 合并回源，避免热门玩家重复打 MySQL；
// 写路径通过 inventory_ledger/item_use_ledger/tower_upgrade_ledger 幂等流水保证重试不重复发道具/扣费/升级。
type Service struct {
	inventoryv1.UnimplementedInventoryServer

	repo      *repo.Repository
	rdb       redis.UniversalClient
	wallet    walletv1.WalletClient
	player    playerv1.PlayerClient
	configCli configv1.ConfigClient
	logger    *zap.Logger

	items      *cache.Loader
	towers     *cache.Loader
	towerCfgs  *cache.Loader
	itemConfig *cache.Loader
}

// New 构造 inventory 服务。rdb 可为 nil（仅本地缓存）。
func New(
	r *repo.Repository,
	rdb redis.UniversalClient,
	walletCli walletv1.WalletClient,
	configCli configv1.ConfigClient,
	playerCli playerv1.PlayerClient,
	logger *zap.Logger,
) *Service {
	// 本地 TTL 短于 Redis，写后失效只影响本实例时也能在秒级内自愈
	local := cache.NewLocal(20000, 5*time.Second)
	cfgLocal := cache.NewLocal(1024, 5*time.Second)
	return &Service{
		repo:       r,
		rdb:        rdb,
		wallet:     walletCli,
		player:     playerCli,
		configCli:  configCli,
		logger:     logger,
		items:      cache.NewLoader(local, rdb, "inventory:items:", cacheTTL),
		towers:     cache.NewLoader(local, rdb, "inventory:towers:", cacheTTL),
		towerCfgs:  cache.NewLoader(cfgLocal, rdb, "inventory:tower_cfg:", cacheTTL),
		itemConfig: cache.NewLoader(cfgLocal, rdb, "inventory:item_cfg:", cacheTTL),
	}
}

// GetInventory 查询玩家背包，优先读缓存。
func (s *Service) GetInventory(ctx context.Context, req *inventoryv1.GetInventoryRequest) (*inventoryv1.InventoryReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	var items []*inventoryv1.ItemStack
	_, err := s.items.GetOrLoadJSON(ctx, key(playerID), &items,
		func(ctx context.Context) (any, bool, error) {
			rows, err := s.repo.ListItems(ctx, playerID)
			if err != nil {
				return nil, false, err
			}
			out := make([]*inventoryv1.ItemStack, 0, len(rows))
			for _, it := range rows {
				out = append(out, &inventoryv1.ItemStack{ItemId: it.ItemID, Count: it.Count})
			}
			return out, true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, "list inventory failed")
	}
	return &inventoryv1.InventoryReply{Items: items}, nil
}

// AddItem 发放道具。biz_id 非空时保证幂等。
func (s *Service) AddItem(ctx context.Context, req *inventoryv1.AddItemRequest) (*inventoryv1.AddItemReply, error) {
	if req.GetPlayerId() <= 0 || req.GetItemId() <= 0 || req.GetCount() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id, item_id and positive count required")
	}
	total, _, err := s.repo.AddItem(ctx, req.GetPlayerId(), req.GetItemId(), req.GetCount(), req.GetBizId())
	if err != nil {
		s.logger.Error("add item",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.Int32("item_id", req.GetItemId()),
			zap.String("biz_id", req.GetBizId()),
			zap.Error(err))
		return nil, status.Error(codes.Internal, "add item failed")
	}
	s.invalidate(ctx, req.GetPlayerId())
	return &inventoryv1.AddItemReply{Ok: true, Count: total}, nil
}

// ConsumeItem 扣减道具，数量不足时返回 ok=false（非错误）。
func (s *Service) ConsumeItem(ctx context.Context, req *inventoryv1.ConsumeItemRequest) (*inventoryv1.ConsumeItemReply, error) {
	if req.GetPlayerId() <= 0 || req.GetItemId() <= 0 || req.GetCount() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id, item_id and positive count required")
	}
	ok, remaining, err := s.repo.ConsumeItem(ctx, req.GetPlayerId(), req.GetItemId(), req.GetCount())
	if err != nil {
		return nil, status.Error(codes.Internal, "consume item failed")
	}
	if !ok {
		return &inventoryv1.ConsumeItemReply{Ok: false, Remaining: remaining, Reason: "insufficient item count"}, nil
	}
	s.invalidate(ctx, req.GetPlayerId())
	return &inventoryv1.ConsumeItemReply{Ok: true, Remaining: remaining}, nil
}

// UnlockTower 解锁防御塔（幂等）。
func (s *Service) UnlockTower(ctx context.Context, req *inventoryv1.UnlockTowerRequest) (*inventoryv1.UnlockTowerReply, error) {
	if req.GetPlayerId() <= 0 || req.GetTowerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and tower_id required")
	}
	level, err := s.repo.UnlockTower(ctx, req.GetPlayerId(), req.GetTowerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "unlock tower failed")
	}
	_ = s.towers.Invalidate(ctx, key(req.GetPlayerId()))
	return &inventoryv1.UnlockTowerReply{Ok: true, Level: level}, nil
}

// GetTowers 查询已解锁防御塔，优先读缓存。
func (s *Service) GetTowers(ctx context.Context, req *inventoryv1.GetTowersRequest) (*inventoryv1.GetTowersReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	var towers []*inventoryv1.TowerInfo
	_, err := s.towers.GetOrLoadJSON(ctx, key(playerID), &towers,
		func(ctx context.Context) (any, bool, error) {
			rows, err := s.repo.ListTowers(ctx, playerID)
			if err != nil {
				return nil, false, err
			}
			out := make([]*inventoryv1.TowerInfo, 0, len(rows))
			for _, t := range rows {
				out = append(out, &inventoryv1.TowerInfo{TowerId: t.TowerID, Level: t.Level})
			}
			return out, true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, "list towers failed")
	}
	return &inventoryv1.GetTowersReply{Towers: towers}, nil
}

// UpgradeTower 解锁或升级防御塔。
//
// 扣费走 wallet 对应币种账本或材料幂等消耗，升级流水唯一键 (player_id, biz_id)
// 保证同一 biz_id 重试返回首次升级结果而不重复扣费/升级。
func (s *Service) UpgradeTower(ctx context.Context, req *inventoryv1.UpgradeTowerRequest) (*inventoryv1.UpgradeTowerReply, error) {
	playerID, towerID := req.GetPlayerId(), req.GetTowerId()
	bizID := strings.TrimSpace(req.GetBizId())
	if playerID <= 0 || towerID <= 0 || bizID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, tower_id and biz_id required")
	}
	if len(bizID) > 64 {
		return nil, status.Error(codes.InvalidArgument, "biz_id too long")
	}

	release, err := s.acquireTowerLock(ctx, playerID, towerID)
	if err != nil {
		return nil, err
	}
	defer release()

	// 先查升级流水：重复请求直接返回首次结果
	existing, err := s.repo.GetTowerUpgradeLedger(ctx, playerID, bizID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query upgrade ledger failed")
	}
	if existing != nil {
		return &inventoryv1.UpgradeTowerReply{
			Ok:        true,
			Level:     existing.ToLevel,
			Cost:      existing.Cost,
			Currency:  existing.Currency,
			Duplicate: true,
		}, nil
	}

	cfg, err := s.getTowerConfig(ctx, towerID)
	if err != nil {
		return nil, err
	}
	cur, err := s.repo.GetTower(ctx, playerID, towerID)
	if err != nil {
		return nil, status.Error(codes.Internal, "query tower failed")
	}

	unlock := cur == nil
	var fromLevel, toLevel int32
	var cost int64
	var currency string
	if unlock {
		fromLevel = 0
		toLevel = 1
		cost = cfg.GetUnlockCost()
		currency = cfg.GetUnlockCurrency()
		if currency == "" {
			currency = repo.CurrencyGold
		}
	} else {
		fromLevel = cur.Level
		if cfg.GetMaxLevel() > 0 && fromLevel >= cfg.GetMaxLevel() {
			return &inventoryv1.UpgradeTowerReply{Ok: false, Reason: "max level reached", Level: fromLevel}, nil
		}
		toLevel = fromLevel + 1
		cost = cfg.GetUpgradeCostBase() + int64(fromLevel-1)*cfg.GetUpgradeCostStep()
		if cost < 0 {
			cost = 0
		}
		currency = cfg.GetUpgradeCurrency()
		if currency == "" {
			currency = repo.CurrencyGold
		}
	}

	if cost > 0 {
		if err := s.chargeTower(ctx, playerID, cost, currency, bizID); err != nil {
			if errors.Is(err, errInsufficientCharge) {
				return &inventoryv1.UpgradeTowerReply{
					Ok: false, Reason: fmt.Sprintf("insufficient %s balance", currency), Level: fromLevel,
				}, nil
			}
			if errors.Is(err, errUnsupportedCharge) {
				return nil, status.Errorf(codes.FailedPrecondition, "unsupported charge currency: %s", currency)
			}
			s.logger.Error("charge tower upgrade",
				zap.Int64("player_id", playerID), zap.Int32("tower_id", towerID),
				zap.String("currency", currency), zap.Int64("cost", cost), zap.Error(err))
			return nil, status.Error(codes.Unavailable, "charge tower upgrade failed")
		}
	}

	duplicate, err := s.repo.ApplyTowerUpgrade(ctx, playerID, towerID, fromLevel, toLevel, cost, currency, bizID, unlock)
	if errors.Is(err, repo.ErrTowerStateChanged) {
		return nil, status.Error(codes.Aborted, "tower upgraded concurrently, retry with new biz_id")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "apply tower upgrade failed")
	}
	if duplicate {
		// 并发相同 biz_id 已被其他请求完成：回读流水返回一致结果
		if ledger, lerr := s.repo.GetTowerUpgradeLedger(ctx, playerID, bizID); lerr == nil && ledger != nil {
			return &inventoryv1.UpgradeTowerReply{
				Ok: true, Level: ledger.ToLevel, Cost: ledger.Cost, Currency: ledger.Currency, Duplicate: true,
			}, nil
		}
	}
	_ = s.towers.Invalidate(ctx, key(playerID))
	return &inventoryv1.UpgradeTowerReply{
		Ok: true, Level: toLevel, Cost: cost, Currency: currency,
	}, nil
}

// UseItem 消耗道具并按配置发放效果奖励。
//
// 消耗通过 item_use_ledger 幂等；效果奖励通过 player.AddReward 与
// inventory_ledger 发放，均带同一 biz_id 派生键，重试不会重复扣减或重复发奖。
func (s *Service) UseItem(ctx context.Context, req *inventoryv1.UseItemRequest) (*inventoryv1.UseItemReply, error) {
	playerID, itemID, count := req.GetPlayerId(), req.GetItemId(), req.GetCount()
	bizID := strings.TrimSpace(req.GetBizId())
	if playerID <= 0 || itemID <= 0 || count <= 0 || bizID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, item_id, positive count and biz_id required")
	}
	// 派生奖励流水号会追加 "item_use:" 与 ":item:<id>" 前缀/后缀，限制长度避免超过 64/128 列宽
	if len(bizID) > 48 {
		return nil, status.Error(codes.InvalidArgument, "biz_id too long")
	}
	cfg, err := s.getItemConfig(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		metrics.InventoryUseItemTotal.WithLabelValues("rejected").Inc()
		return &inventoryv1.UseItemReply{Ok: false, Reason: "item config not found"}, nil
	}
	if !cfg.GetEnabled() {
		metrics.InventoryUseItemTotal.WithLabelValues("rejected").Inc()
		return &inventoryv1.UseItemReply{Ok: false, Reason: "item disabled"}, nil
	}
	effect, err := reward.Parse(cfg.GetEffectJson())
	if err != nil {
		s.logger.Error("invalid item effect config", zap.Int32("item_id", itemID), zap.Error(err))
		metrics.InventoryUseItemTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "invalid item config")
	}

	duplicate, _, err := s.repo.ConsumeItemIdempotent(ctx, playerID, itemID, count, bizID)
	if errors.Is(err, repo.ErrInsufficientItem) {
		remaining, _ := s.repo.GetItemCount(ctx, playerID, itemID)
		metrics.InventoryUseItemTotal.WithLabelValues("rejected").Inc()
		return &inventoryv1.UseItemReply{Ok: false, Reason: "insufficient item count", Remaining: remaining}, nil
	}
	if err != nil {
		metrics.InventoryUseItemTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "consume item failed")
	}
	s.invalidate(ctx, playerID)

	grant := effect.Scale(count)
	grantBizID := "item_use:" + bizID
	if err := s.grantUseEffect(ctx, playerID, grantBizID, grant); err != nil {
		s.logger.Error("grant item use effect",
			zap.Int64("player_id", playerID), zap.Int32("item_id", itemID),
			zap.String("biz_id", bizID), zap.Error(err))
		metrics.InventoryUseItemTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant item effect failed")
	}
	if duplicate {
		metrics.InventoryUseItemTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.InventoryUseItemTotal.WithLabelValues("ok").Inc()
	}
	s.invalidate(ctx, playerID)
	remaining, _ := s.repo.GetItemCount(ctx, playerID, itemID)
	items := make([]*inventoryv1.ItemStack, 0, len(grant.Items))
	for _, it := range grant.Items {
		items = append(items, &inventoryv1.ItemStack{ItemId: it.ItemID, Count: it.Count})
	}
	return &inventoryv1.UseItemReply{
		Ok:        true,
		Remaining: remaining,
		Gold:      grant.Gold,
		Diamond:   grant.Diamond,
		Items:     items,
		Duplicate: duplicate,
	}, nil
}

// chargeTower 扣减升级费用：支持 gold/diamond 账本与 material:<itemID> 材料。
func (s *Service) chargeTower(ctx context.Context, playerID int64, cost int64, currency, bizID string) error {
	currency = strings.ToLower(strings.TrimSpace(currency))
	switch {
	case currency == "" || currency == repo.CurrencyGold || currency == repo.CurrencyDiamond:
		if currency == "" {
			currency = repo.CurrencyGold
		}
		if s.wallet == nil {
			return fmt.Errorf("wallet client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err := s.wallet.Debit(callCtx, &walletv1.DebitRequest{
			PlayerId: playerID,
			Amount:   cost,
			BizType:  "tower_upgrade",
			BizId:    bizID,
			Currency: currency,
		})
		if err != nil {
			if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
				return errInsufficientCharge
			}
			return err
		}
		return nil
	case strings.HasPrefix(currency, "material:"):
		itemID, err := strconv.Atoi(strings.TrimPrefix(currency, "material:"))
		if err != nil || itemID <= 0 {
			return errUnsupportedCharge
		}
		_, _, err = s.repo.ConsumeItemIdempotent(ctx, playerID, int32(itemID), cost, "tower_material:"+bizID)
		if errors.Is(err, repo.ErrInsufficientItem) {
			return errInsufficientCharge
		}
		if err != nil {
			return err
		}
		s.invalidate(ctx, playerID)
		return nil
	default:
		return errUnsupportedCharge
	}
}

// grantUseEffect 发放道具使用效果：货币/经验交给 player（内部走 wallet 强一致账本），道具走本地幂等流水。
func (s *Service) grantUseEffect(ctx context.Context, playerID int64, bizID string, rw *reward.Reward) error {
	if rw.Gold > 0 || rw.Diamond > 0 || rw.Exp > 0 {
		if s.player == nil {
			return fmt.Errorf("player client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: playerID,
			Gold:     rw.Gold,
			Diamond:  rw.Diamond,
			Exp:      rw.Exp,
			BizId:    bizID,
		})
		cancel()
		if err != nil {
			return fmt.Errorf("player reward: %w", err)
		}
	}
	for _, it := range rw.Items {
		if _, _, err := s.repo.AddItem(ctx, playerID, it.ItemID, it.Count, fmt.Sprintf("%s:item:%d", bizID, it.ItemID)); err != nil {
			return fmt.Errorf("add effect item %d: %w", it.ItemID, err)
		}
	}
	return nil
}

// getTowerConfig 读取防御塔升级配置（两级缓存 60s），未配置返回 NotFound。
func (s *Service) getTowerConfig(ctx context.Context, towerID int32) (*configv1.TowerLevelConfigInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var list []*configv1.TowerLevelConfigInfo
	found, err := s.towerCfgs.GetOrLoadJSON(ctx, "all", &list,
		func(ctx context.Context) (any, bool, error) {
			if s.configCli == nil {
				return nil, false, status.Error(codes.Unavailable, "config service unavailable")
			}
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.GetTowerLevels(callCtx, &configv1.GetTowerLevelsRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply.GetTowers(), true, nil
		})
	if err != nil {
		return nil, mapDownstreamErr(err, "config service unavailable")
	}
	if !found {
		return nil, status.Error(codes.NotFound, "tower config not found")
	}
	for _, cfg := range list {
		if cfg.GetTowerId() == towerID {
			return cfg, nil
		}
	}
	return nil, status.Error(codes.NotFound, "tower config not found")
}

// getItemConfig 读取道具效果配置（两级缓存 60s），配置缺失返回 (nil, nil)。
func (s *Service) getItemConfig(ctx context.Context, itemID int32) (*configv1.ItemConfigInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var info *configv1.ItemConfigInfo
	found, err := s.itemConfig.GetOrLoadJSON(ctx, strconv.Itoa(int(itemID)), &info,
		func(ctx context.Context) (any, bool, error) {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			reply, err := s.configCli.GetItemConfig(callCtx, &configv1.GetItemConfigRequest{ItemId: itemID})
			if err != nil {
				if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
					return nil, false, nil
				}
				return nil, false, err
			}
			return reply, true, nil
		})
	if err != nil {
		return nil, mapDownstreamErr(err, "config service unavailable")
	}
	if !found {
		return nil, nil
	}
	return info, nil
}

// acquireTowerLock 获取玩家+塔维度的升级锁；rdb 为空（单测）时跳过锁。
func (s *Service) acquireTowerLock(ctx context.Context, playerID int64, towerID int32) (func(), error) {
	if s.rdb == nil {
		return func() {}, nil
	}
	release, ok, err := lock.Acquire(ctx, s.rdb, fmt.Sprintf("lock:tower_upgrade:%d:%d", playerID, towerID), 10*time.Second)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "acquire tower lock failed")
	}
	if !ok {
		return nil, status.Error(codes.Aborted, "tower upgrade in progress")
	}
	return release, nil
}

// mapDownstreamErr 将 config 服务的 NotFound/InvalidArgument 透传为业务状态码。
func mapDownstreamErr(err error, fallbackMsg string) error {
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.NotFound:
			return status.Error(codes.NotFound, st.Message())
		case codes.InvalidArgument:
			return status.Error(codes.InvalidArgument, st.Message())
		}
	}
	return status.Error(codes.Unavailable, fallbackMsg)
}

// invalidate 在道具数量变化后清理该玩家背包缓存。
func (s *Service) invalidate(ctx context.Context, playerID int64) {
	if err := s.items.Invalidate(ctx, key(playerID)); err != nil {
		s.logger.Warn("invalidate inventory cache", zap.Int64("player_id", playerID), zap.Error(err))
	}
}

func key(playerID int64) string { return fmt.Sprintf("%d", playerID) }
