// Package service 实现 inventory 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	"ngame/internal/inventory/repo"
)

const cacheTTL = 60 * time.Second

// Service 实现 inventory.v1.Inventory 服务。
//
// 背包与防御塔读取走 Redis 缓存（60s），写操作后立即失效缓存，
// 保证同一玩家在短时间内的读请求不会反复打到 MySQL。
type Service struct {
	inventoryv1.UnimplementedInventoryServer

	repo   *repo.Repository
	rdb    *redis.Client
	logger *zap.Logger
}

// New 构造 inventory 服务。
func New(r *repo.Repository, rdb *redis.Client, logger *zap.Logger) *Service {
	return &Service{repo: r, rdb: rdb, logger: logger}
}

// GetInventory 查询玩家背包，优先读缓存。
func (s *Service) GetInventory(ctx context.Context, req *inventoryv1.GetInventoryRequest) (*inventoryv1.InventoryReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	key := inventoryKey(req.GetPlayerId())
	reply := &inventoryv1.InventoryReply{}
	if s.getCache(ctx, key, reply) {
		return reply, nil
	}
	items, err := s.repo.ListItems(ctx, req.GetPlayerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "list inventory failed")
	}
	out := make([]*inventoryv1.ItemStack, 0, len(items))
	for _, it := range items {
		out = append(out, &inventoryv1.ItemStack{ItemId: it.ItemID, Count: it.Count})
	}
	reply.Items = out
	s.setCache(ctx, key, reply)
	return reply, nil
}

// AddItem 发放道具。
func (s *Service) AddItem(ctx context.Context, req *inventoryv1.AddItemRequest) (*inventoryv1.AddItemReply, error) {
	if req.GetPlayerId() <= 0 || req.GetItemId() <= 0 || req.GetCount() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id, item_id and positive count required")
	}
	total, err := s.repo.AddItem(ctx, req.GetPlayerId(), req.GetItemId(), req.GetCount())
	if err != nil {
		return nil, status.Error(codes.Internal, "add item failed")
	}
	s.invalidate(ctx, inventoryKey(req.GetPlayerId()))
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
	s.invalidate(ctx, inventoryKey(req.GetPlayerId()))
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
	s.invalidate(ctx, towersKey(req.GetPlayerId()))
	return &inventoryv1.UnlockTowerReply{Ok: true, Level: level}, nil
}

// GetTowers 查询已解锁防御塔，优先读缓存。
func (s *Service) GetTowers(ctx context.Context, req *inventoryv1.GetTowersRequest) (*inventoryv1.GetTowersReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	key := towersKey(req.GetPlayerId())
	reply := &inventoryv1.GetTowersReply{}
	if s.getCache(ctx, key, reply) {
		return reply, nil
	}
	towers, err := s.repo.ListTowers(ctx, req.GetPlayerId())
	if err != nil {
		return nil, status.Error(codes.Internal, "list towers failed")
	}
	out := make([]*inventoryv1.TowerInfo, 0, len(towers))
	for _, t := range towers {
		out = append(out, &inventoryv1.TowerInfo{TowerId: t.TowerID, Level: t.Level})
	}
	reply.Towers = out
	s.setCache(ctx, key, reply)
	return reply, nil
}

// getCache 从 Redis 读取并反序列化缓存；未命中或缓存不可用时返回 false 由调用方回源。
func (s *Service) getCache(ctx context.Context, key string, out any) bool {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func (s *Service) setCache(ctx context.Context, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	if err := s.rdb.Set(ctx, key, raw, cacheTTL).Err(); err != nil {
		s.logger.Warn("set inventory cache", zap.String("key", key), zap.Error(err))
	}
}

func (s *Service) invalidate(ctx context.Context, key string) {
	if err := s.rdb.Del(ctx, key).Err(); err != nil {
		s.logger.Warn("invalidate inventory cache", zap.String("key", key), zap.Error(err))
	}
}

func inventoryKey(playerID int64) string { return fmt.Sprintf("inventory:%d", playerID) }
func towersKey(playerID int64) string    { return fmt.Sprintf("towers:%d", playerID) }
