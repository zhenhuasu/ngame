// Package service 实现 inventory 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	"ngame/internal/inventory/repo"
	"ngame/pkg/cache"
)

// 背包/防御塔属于允许秒级最终一致的数据，使用本地 + Redis 两级缓存。
const cacheTTL = 60 * time.Second

// Service 实现 inventory.v1.Inventory 服务。
//
// 读路径走两级缓存与 singleflight 合并回源，避免热门玩家重复打 MySQL；
// 写路径通过 inventory_ledger 幂等流水保证重试不重复发道具。
type Service struct {
	inventoryv1.UnimplementedInventoryServer

	repo   *repo.Repository
	logger *zap.Logger
	items  *cache.Loader
	towers *cache.Loader
}

// New 构造 inventory 服务。rdb 可为 nil（仅本地缓存）。
func New(r *repo.Repository, rdb redis.UniversalClient, logger *zap.Logger) *Service {
	// 本地 TTL 短于 Redis，写后失效只影响本实例时也能在秒级内自愈
	local := cache.NewLocal(20000, 5*time.Second)
	return &Service{
		repo:   r,
		logger: logger,
		items:  cache.NewLoader(local, rdb, "inventory:items:", cacheTTL),
		towers: cache.NewLoader(local, rdb, "inventory:towers:", cacheTTL),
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

// invalidate 在道具数量变化后清理该玩家背包缓存。
func (s *Service) invalidate(ctx context.Context, playerID int64) {
	if err := s.items.Invalidate(ctx, key(playerID)); err != nil {
		s.logger.Warn("invalidate inventory cache", zap.Int64("player_id", playerID), zap.Error(err))
	}
}

func key(playerID int64) string { return fmt.Sprintf("%d", playerID) }
