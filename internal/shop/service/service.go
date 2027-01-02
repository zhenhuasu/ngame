// Package service 实现 shop 虚拟商店服务的业务逻辑与 gRPC 接口。
//
// 商店购买是典型的跨服务编排：占用限购 → 创建订单 → 扣款 → 发货。
// 为避免“扣了钱没发货”或“重复发货”，订单状态机与幂等键这样配合：
//   - 订单按 (player_id, biz_id) 唯一，客户端重试携带同一 biz_id 得到同一订单；
//   - 扣款 wallet.Debit 使用 biz_type=shop_purchase、biz_id=shop:<orderID> 幂等；
//   - 发货 player.AddReward / inventory.AddItem 使用 biz_id=shop:<orderID> 派生键幂等；
//   - 每一步成功后才用条件更新推进订单状态，后台补偿循环按状态重试未完成步骤。
package service

import (
	"context"
	"encoding/json"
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
	shopv1 "ngame/api/gen/go/shop/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/shop/model"
	"ngame/internal/shop/repo"
	"ngame/pkg/broker"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/idgen"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// errInsufficientBalance 表示扣款时余额不足，属于业务拒绝而非系统异常。
var errInsufficientBalance = errors.New("insufficient balance")

// Service 实现 shop.v1.Shop 服务。
type Service struct {
	shopv1.UnimplementedShopServer

	repo      *repo.Repository
	rdb       redis.UniversalClient
	wallet    walletv1.WalletClient
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	configCli configv1.ConfigClient
	mq        broker.Broker
	ids       *idgen.Snowflake
	cfg       config.ShopConfig
	logger    *zap.Logger

	products *cache.Loader
}

// New 构造 shop 服务，并为补偿参数填充合理默认值。
func New(
	r *repo.Repository,
	rdb redis.UniversalClient,
	wallet walletv1.WalletClient,
	player playerv1.PlayerClient,
	inventory inventoryv1.InventoryClient,
	configCli configv1.ConfigClient,
	mq broker.Broker,
	ids *idgen.Snowflake,
	cfg config.ShopConfig,
	logger *zap.Logger,
) *Service {
	if cfg.CreatedTimeoutSeconds <= 0 {
		cfg.CreatedTimeoutSeconds = 300
	}
	if cfg.ChargedTimeoutSeconds <= 0 {
		cfg.ChargedTimeoutSeconds = 30
	}
	if cfg.CompensateIntervalSec <= 0 {
		cfg.CompensateIntervalSec = 10
	}
	if cfg.CompensateBatchSize <= 0 {
		cfg.CompensateBatchSize = 100
	}
	if cfg.CompensateMaxRetries <= 0 {
		cfg.CompensateMaxRetries = 5
	}
	if cfg.LimitCacheSeconds <= 0 {
		cfg.LimitCacheSeconds = 2
	}
	local := cache.NewLocal(64, time.Duration(cfg.LimitCacheSeconds)*time.Second)
	return &Service{
		repo:      r,
		rdb:       rdb,
		wallet:    wallet,
		player:    player,
		inventory: inventory,
		configCli: configCli,
		mq:        mq,
		ids:       ids,
		cfg:       cfg,
		logger:    logger,
		products:  cache.NewLoader(local, rdb, "shop:products:", 60*time.Second),
	}
}

// ListProducts 返回当前生效的商品列表，并计算玩家剩余限购次数。
func (s *Service) ListProducts(ctx context.Context, req *shopv1.ListProductsRequest) (*shopv1.ListProductsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	products, err := s.loadProducts(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load shop products failed")
	}
	limits, err := s.repo.ListUsedLimits(ctx, req.GetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query purchase limits failed", err)
	}
	used := make(map[string]int32, len(limits))
	for _, l := range limits {
		used[l.ProductID+"|"+l.PeriodKey] = l.Used
	}
	now := time.Now()
	out := make([]*shopv1.ProductInfo, 0, len(products))
	for _, p := range products {
		if !p.GetEnabled() || !inTimeWindow(p, now) {
			continue
		}
		remaining := int32(-1)
		if periodKey, limited := limitPeriod(p.GetLimitType(), now); limited && p.GetLimitCount() > 0 {
			remaining = p.GetLimitCount() - used[p.GetProductId()+"|"+periodKey]
			if remaining < 0 {
				remaining = 0
			}
		}
		out = append(out, &shopv1.ProductInfo{
			ProductId:   p.GetProductId(),
			Name:        p.GetName(),
			Description: p.GetDescription(),
			Currency:    p.GetCurrency(),
			Price:       p.GetPrice(),
			RewardJson:  p.GetRewardJson(),
			LimitType:   p.GetLimitType(),
			LimitCount:  p.GetLimitCount(),
			Remaining:   remaining,
			StartAt:     p.GetStartAt(),
			EndAt:       p.GetEndAt(),
			SortOrder:   p.GetSortOrder(),
		})
	}
	return &shopv1.ListProductsReply{Products: out}, nil
}

// Buy 购买商品：幂等创建订单、扣款并同步发货。
//
// 依赖暂时不可用时返回 Unavailable 并保留订单状态（created/charged），
// 客户端用同一 biz_id 重试或等待后台补偿即可完成，不会重复扣款/发货。
func (s *Service) Buy(ctx context.Context, req *shopv1.BuyRequest) (*shopv1.BuyReply, error) {
	playerID := req.GetPlayerId()
	productID := strings.TrimSpace(req.GetProductId())
	bizID := strings.TrimSpace(req.GetBizId())
	if playerID <= 0 || productID == "" || bizID == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, product_id and biz_id required")
	}
	if len(bizID) > 64 {
		return nil, status.Error(codes.InvalidArgument, "biz_id too long")
	}

	// 1. 幂等重放：同一 biz_id 已有订单时继续推进其状态，不重复占用限购
	if existing, err := s.repo.GetOrderByBiz(ctx, playerID, bizID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "query order failed", err)
	} else if existing != nil {
		order, perr := s.processOrder(ctx, playerID, existing.ID)
		if perr != nil {
			metrics.ShopPurchaseTotal.WithLabelValues("failed").Inc()
			return nil, status.Error(codes.Unavailable, "order processing failed, retry with same biz_id")
		}
		reply := buildBuyReply(order, true)
		if reply.GetOk() {
			metrics.ShopPurchaseTotal.WithLabelValues("duplicate").Inc()
		} else {
			metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
		}
		return reply, nil
	}

	// 2. 校验商品配置与上下架时间
	products, err := s.loadProducts(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "load shop products failed")
	}
	product := findProduct(products, productID)
	now := time.Now()
	if product == nil || !product.GetEnabled() || !inTimeWindow(product, now) {
		metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
		return &shopv1.BuyReply{Ok: false, Reason: "product not available", ProductId: productID}, nil
	}
	if product.GetPrice() < 0 {
		return nil, errs.Internal(ctx, s.logger, "invalid product price",
			fmt.Errorf("invalid product price %d: product_id=%s", product.GetPrice(), productID))
	}
	currency := normalizeCurrency(product.GetCurrency())
	if product.GetPrice() > 0 && currency != "gold" && currency != "diamond" {
		return nil, errs.Internal(ctx, s.logger, "invalid product currency",
			fmt.Errorf("invalid product currency %q: product_id=%s", product.GetCurrency(), productID))
	}

	// 3. Redis 快速拒绝：仅作高并发保护，最终以 DB 事务内限购计数为准
	periodKey, limited := limitPeriod(product.GetLimitType(), now)
	limitCount := product.GetLimitCount()
	if limited && limitCount > 0 {
		key := s.limitKey(playerID, productID, periodKey)
		if val, err := s.rdbGetInt(ctx, key); err == nil && val >= int64(limitCount) {
			metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
			return &shopv1.BuyReply{
				Ok: false, Reason: "purchase limit exceeded", ProductId: productID,
			}, nil
		}
	}

	// 4. DB 事务内占用限购并创建订单
	order := &model.Order{
		ID:          strconv.FormatInt(s.ids.Next(), 10),
		PlayerID:    playerID,
		BizID:       bizID,
		ProductID:   productID,
		Currency:    currency,
		Price:       product.GetPrice(),
		RewardJSON:  product.GetRewardJson(),
		Status:      model.StatusCreated,
		LimitPeriod: periodKey,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	limitApplied := limited && limitCount > 0
	created, existing, err := s.repo.ReserveAndCreateOrder(ctx, order, limitApplied, limitCount)
	if errors.Is(err, repo.ErrLimitExceeded) {
		if limitApplied {
			// 回填 Redis 计数，让后续请求直接被快速拒绝
			s.rdbSetLimit(ctx, s.limitKey(playerID, productID, periodKey), int64(limitCount))
		}
		metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
		return &shopv1.BuyReply{Ok: false, Reason: "purchase limit exceeded", ProductId: productID}, nil
	}
	if err != nil {
		metrics.ShopPurchaseTotal.WithLabelValues("failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "create order failed", err)
	}
	if !created {
		// 并发同 biz_id 请求抢先创建了订单：继续推进同一订单
		order2, perr := s.processOrder(ctx, playerID, existing.ID)
		if perr != nil {
			metrics.ShopPurchaseTotal.WithLabelValues("failed").Inc()
			return nil, status.Error(codes.Unavailable, "order processing failed, retry with same biz_id")
		}
		reply := buildBuyReply(order2, true)
		if reply.GetOk() {
			metrics.ShopPurchaseTotal.WithLabelValues("duplicate").Inc()
		} else {
			metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
		}
		return reply, nil
	}
	if limitApplied {
		s.rdbIncrLimit(ctx, s.limitKey(playerID, productID, periodKey), 1)
	}

	// 5. 扣款并同步发货
	final, err := s.processOrder(ctx, playerID, order.ID)
	if err != nil {
		metrics.ShopPurchaseTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "order processing failed, retry with same biz_id")
	}
	reply := buildBuyReply(final, false)
	if reply.GetOk() {
		metrics.ShopPurchaseTotal.WithLabelValues("ok").Inc()
	} else {
		metrics.ShopPurchaseTotal.WithLabelValues("rejected").Inc()
	}
	return reply, nil
}

// GetOrder 查询单个订单，校验归属防止越权读取。
func (s *Service) GetOrder(ctx context.Context, req *shopv1.GetOrderRequest) (*shopv1.OrderReply, error) {
	if req.GetPlayerId() <= 0 || req.GetOrderId() == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and order_id required")
	}
	order, err := s.repo.GetOrder(ctx, req.GetPlayerId(), req.GetOrderId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query order failed", err)
	}
	if order == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	return toOrderReply(order), nil
}

// RunCompensator 启动后台补偿循环，直到 ctx 取消。
func (s *Service) RunCompensator(ctx context.Context) {
	interval := time.Duration(s.cfg.CompensateIntervalSec) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.logger.Info("shop compensator started", zap.Duration("interval", interval))
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.CompensateOnce(ctx)
		}
	}
}

// CompensateOnce 扫描超时订单并推进：
//   - created 超时：先尝试幂等补扣款（wallet 幂等键保证已扣过不会重复扣），余额不足或超过重试上限关闭并归还限购；
//   - charged 超时：重试幂等发货，超过重试上限标记 failed 并记录告警，等待对账/人工补偿。
//
// 返回本轮扫描或推进订单遇到的错误，供 WorkerGroup 统计连续失败；
// 单笔订单失败不会中断同批其他订单的处理。
func (s *Service) CompensateOnce(ctx context.Context) error {
	var errsList []error
	now := time.Now()
	createdBefore := now.Add(-time.Duration(s.cfg.CreatedTimeoutSeconds) * time.Second)
	orders, err := s.repo.ListStaleOrders(ctx, model.StatusCreated, createdBefore, s.cfg.CompensateBatchSize)
	if err != nil {
		s.logger.Error("scan stale created shop orders", zap.Error(err))
		metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
		errsList = append(errsList, err)
	}
	for i := range orders {
		order := &orders[i]
		updated, perr := s.processOrder(ctx, order.PlayerID, order.ID)
		if perr != nil {
			s.logger.Warn("compensate created order failed",
				zap.String("order_id", order.ID), zap.Int64("player_id", order.PlayerID), zap.Error(perr))
			metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
			errsList = append(errsList, perr)
			if updated != nil && updated.RetryCount >= int32(s.cfg.CompensateMaxRetries) {
				if closed, cerr := s.repo.MarkClosed(ctx, order.PlayerID, order.ID, "compensate timeout"); cerr == nil && closed {
					s.releaseOrderLimit(ctx, order)
					metrics.ShopCompensateTotal.WithLabelValues("close_created").Inc()
				}
			}
			continue
		}
		if updated != nil && updated.Status == model.StatusDelivered {
			metrics.ShopCompensateTotal.WithLabelValues("retry_deliver").Inc()
		}
	}

	// charging 是扣款占位态：扣款成功但状态推进失败或进程崩溃时，由补偿循环使用同一幂等键重试。
	charging, err := s.repo.ListStaleOrders(ctx, model.StatusCharging, createdBefore, s.cfg.CompensateBatchSize)
	if err != nil {
		s.logger.Error("scan stale charging shop orders", zap.Error(err))
		metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
		errsList = append(errsList, err)
	}
	for i := range charging {
		order := &charging[i]
		updated, perr := s.processOrder(ctx, order.PlayerID, order.ID)
		if perr != nil {
			s.logger.Error("compensate charging order failed, manual check required",
				zap.String("order_id", order.ID), zap.Int64("player_id", order.PlayerID), zap.Error(perr))
			metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
			errsList = append(errsList, perr)
			if updated != nil && updated.RetryCount >= int32(s.cfg.CompensateMaxRetries) {
				if changed, ferr := s.repo.MarkFailed(ctx, order.PlayerID, order.ID, "charge failed after retries"); ferr == nil && changed {
					s.logger.Error("charging order marked failed, needs reconcile",
						zap.String("order_id", order.ID), zap.Int64("player_id", order.PlayerID))
				}
			}
			continue
		}
		if updated != nil && updated.Status == model.StatusDelivered {
			metrics.ShopCompensateTotal.WithLabelValues("retry_deliver").Inc()
		}
	}

	chargedBefore := now.Add(-time.Duration(s.cfg.ChargedTimeoutSeconds) * time.Second)
	charged, err := s.repo.ListStaleOrders(ctx, model.StatusCharged, chargedBefore, s.cfg.CompensateBatchSize)
	if err != nil {
		s.logger.Error("scan stale charged shop orders", zap.Error(err))
		metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
		errsList = append(errsList, err)
	}
	for i := range charged {
		order := &charged[i]
		updated, perr := s.processOrder(ctx, order.PlayerID, order.ID)
		if perr != nil {
			s.logger.Error("compensate charged order failed, manual check required",
				zap.String("order_id", order.ID), zap.Int64("player_id", order.PlayerID), zap.Error(perr))
			metrics.ShopCompensateTotal.WithLabelValues("failed").Inc()
			errsList = append(errsList, perr)
			if updated != nil && updated.RetryCount >= int32(s.cfg.CompensateMaxRetries) {
				if changed, ferr := s.repo.MarkFailed(ctx, order.PlayerID, order.ID, "delivery failed after retries"); ferr == nil && changed {
					s.logger.Error("charged order marked failed, needs reconcile",
						zap.String("order_id", order.ID), zap.Int64("player_id", order.PlayerID))
				}
			}
			continue
		}
		if updated != nil && updated.Status == model.StatusDelivered {
			metrics.ShopCompensateTotal.WithLabelValues("retry_deliver").Inc()
		}
	}
	return errors.Join(errsList...)
}

// processOrder 把订单推进到终态或可继续状态，返回最新订单。
//
// 失败时负责递增 retry_count 并返回错误；业务失败（余额不足）会把订单标记 failed
// 并归还限购，返回 (order, nil) 让调用方区分“业务拒绝”与“系统异常”。
func (s *Service) processOrder(ctx context.Context, playerID int64, orderID string) (*model.Order, error) {
	order, err := s.repo.GetOrder(ctx, playerID, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, fmt.Errorf("order not found: %s", orderID)
	}
	// 状态机最多两次有效迁移（created→charged→delivered），循环做有界保护
	for i := 0; i < 4; i++ {
		switch order.Status {
		case model.StatusDelivered, model.StatusFailed, model.StatusClosed,
			model.StatusRefunding, model.StatusRefunded:
			return order, nil
		case model.StatusCreated, model.StatusCharging:
			if err := s.charge(ctx, order); err != nil {
				if errors.Is(err, errInsufficientBalance) {
					changed, merr := s.repo.MarkFailed(ctx, playerID, order.ID,
						fmt.Sprintf("insufficient %s balance", order.Currency))
					if merr != nil {
						return order, merr
					}
					if changed {
						s.releaseOrderLimit(ctx, order)
					}
					reloaded, rerr := s.repo.GetOrder(ctx, playerID, orderID)
					if rerr != nil || reloaded == nil {
						return order, rerr
					}
					return reloaded, nil
				}
				s.recordRetry(ctx, order, err)
				return order, err
			}
		case model.StatusCharged:
			if err := s.deliver(ctx, order); err != nil {
				s.recordRetry(ctx, order, err)
				return order, err
			}
		default:
			return order, fmt.Errorf("unknown order status: %s", order.Status)
		}
		reloaded, rerr := s.repo.GetOrder(ctx, playerID, orderID)
		if rerr != nil {
			return order, rerr
		}
		if reloaded == nil {
			return order, fmt.Errorf("order disappeared: %s", orderID)
		}
		order = reloaded
	}
	return order, nil
}

// charge 执行扣款并把订单推进到 charged。
//
// 价格快照为 0 的商品跳过 wallet 调用，直接推进状态机。
// wallet.Debit 以 shop:<orderID> 为幂等键，重试不会重复扣款。
func (s *Service) charge(ctx context.Context, order *model.Order) error {
	// 先条件占用 charging，再发起扣款：管理端关单只接受 created，因此不会出现
	// 扣款进行中订单被关闭导致“钱扣了单关了”的竞态；并发方推进了状态则直接返回重读。
	if order.Status == model.StatusCreated {
		changed, err := s.repo.MarkCharging(ctx, order.PlayerID, order.ID)
		if err != nil {
			return fmt.Errorf("mark charging: %w", err)
		}
		if !changed {
			return nil
		}
		order.Status = model.StatusCharging
	}
	if order.Status != model.StatusCharging {
		return nil
	}
	if order.Price > 0 {
		if s.wallet == nil {
			return fmt.Errorf("wallet client unavailable")
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, err := s.wallet.Debit(callCtx, &walletv1.DebitRequest{
			PlayerId: order.PlayerID,
			Amount:   order.Price,
			BizType:  "shop_purchase",
			BizId:    "shop:" + order.ID,
			Currency: order.Currency,
		})
		if err != nil {
			if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
				return errInsufficientBalance
			}
			return fmt.Errorf("debit wallet: %w", err)
		}
	}
	changed, err := s.repo.MarkCharged(ctx, order.PlayerID, order.ID)
	if err != nil {
		return fmt.Errorf("mark charged: %w", err)
	}
	_ = changed // 条件更新失败表示并发请求已推进到 charged/delivered，后续重读即可
	return nil
}

// deliver 按订单快照发放奖励并把订单推进到 delivered。
//
// 奖励中的金币/钻石/经验统一走 player.AddReward（内部 wallet 入账 + reward_ledger），
// 道具走 inventory.AddItem；全部使用 shop:<orderID> 派生幂等键，可安全重试。
func (s *Service) deliver(ctx context.Context, order *model.Order) error {
	rw, err := reward.Parse(order.RewardJSON)
	if err != nil {
		return fmt.Errorf("parse order reward: %w", err)
	}
	bizID := "shop:" + order.ID
	if rw.Gold > 0 || rw.Diamond > 0 || rw.Exp > 0 {
		if s.player == nil {
			return fmt.Errorf("player client unavailable")
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, err := s.player.AddReward(callCtx, &playerv1.AddRewardRequest{
			PlayerId: order.PlayerID,
			Gold:     rw.Gold,
			Diamond:  rw.Diamond,
			Exp:      rw.Exp,
			BizId:    bizID,
		})
		if err != nil {
			return fmt.Errorf("grant reward: %w", err)
		}
	}
	for _, it := range rw.Items {
		if s.inventory == nil {
			return fmt.Errorf("inventory client unavailable")
		}
		callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: order.PlayerID,
			ItemId:   it.ItemID,
			Count:    it.Count,
			BizId:    fmt.Sprintf("%s:item:%d", bizID, it.ItemID),
		})
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	// 先发布购买事件再推进 delivered：事件发布失败时保留 charged 状态让补偿重试，
	// 重复发布会由消费端 event_id 幂等去重，避免“已发货但任务进度永久丢失”。
	if err := s.publishPurchased(ctx, order); err != nil {
		return fmt.Errorf("publish purchased: %w", err)
	}
	if _, err := s.repo.MarkDelivered(ctx, order.PlayerID, order.ID); err != nil {
		return fmt.Errorf("mark delivered: %w", err)
	}
	return nil
}

// publishPurchased 发布订单发货完成事件；mq 未配置时跳过（单测/本地最小依赖）。
func (s *Service) publishPurchased(ctx context.Context, order *model.Order) error {
	if s.mq == nil {
		return nil
	}
	now := time.Now()
	evt := event.ShopPurchased{
		EventID:     "shop:purchased:" + order.ID,
		OrderID:     order.ID,
		PlayerID:    order.PlayerID,
		ProductID:   order.ProductID,
		Currency:    order.Currency,
		Price:       order.Price,
		PurchasedAt: now.Unix(),
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	return s.mq.Publish(ctx, event.SubjectShopPurchased, strconv.FormatInt(order.PlayerID, 10), payload)
}

// recordRetry 记录一次处理失败的重试次数与原因，日志只做摘要避免刷屏。
func (s *Service) recordRetry(ctx context.Context, order *model.Order, cause error) {
	reason := cause.Error()
	if len(reason) > 120 {
		reason = reason[:120]
	}
	if _, err := s.repo.IncRetry(ctx, order.PlayerID, order.ID, reason); err != nil {
		s.logger.Error("record shop order retry",
			zap.String("order_id", order.ID), zap.Error(err))
	}
}

// releaseOrderLimit 归还订单占用的限购额度，并同步减少 Redis 快速拒绝计数。
// 只有在 MarkFailed/MarkClosed 条件更新成功（订单确实从进行中迁移到终态）后才调用，
// 保证同一订单不会重复归还额度。
func (s *Service) releaseOrderLimit(ctx context.Context, order *model.Order) {
	if order.LimitPeriod == "" {
		return
	}
	if err := s.repo.ReleaseLimit(ctx, order.PlayerID, order.ProductID, order.LimitPeriod); err != nil {
		s.logger.Error("release shop purchase limit",
			zap.String("order_id", order.ID), zap.Error(err))
		return
	}
	s.rdbIncrLimit(ctx, s.limitKey(order.PlayerID, order.ProductID, order.LimitPeriod), -1)
}

// loadProducts 读取商品配置（本地 + Redis 两级缓存 60s）。
func (s *Service) loadProducts(ctx context.Context) ([]*configv1.ShopProductInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	var list []*configv1.ShopProductInfo
	found, err := s.products.GetOrLoadJSON(ctx, "all", &list,
		func(ctx context.Context) (any, bool, error) {
			callCtx := grpcx.WithCallTier(ctx, grpcx.TierNormal)
			reply, err := s.configCli.GetShopProducts(callCtx, &configv1.GetShopProductsRequest{})
			if err != nil {
				return nil, false, err
			}
			return reply.GetProducts(), true, nil
		})
	if err != nil {
		s.logger.Error("load shop products", zap.Error(err))
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return list, nil
}

// findProduct 在商品列表中按 ID 查找，未找到返回 nil。
func findProduct(products []*configv1.ShopProductInfo, productID string) *configv1.ShopProductInfo {
	for _, p := range products {
		if p.GetProductId() == productID {
			return p
		}
	}
	return nil
}

// inTimeWindow 判断当前时间是否在商品上下架窗口内，0 表示不限制。
func inTimeWindow(p *configv1.ShopProductInfo, now time.Time) bool {
	ts := now.Unix()
	if p.GetStartAt() > 0 && ts < p.GetStartAt() {
		return false
	}
	if p.GetEndAt() > 0 && ts >= p.GetEndAt() {
		return false
	}
	return true
}

// limitPeriod 根据限购类型计算当前周期键，返回 (periodKey, 是否限购)。
// none/未知类型视为不限购；daily 按本地日期，weekly 按 ISO 周（跨年周归属 ISO 年）。
func limitPeriod(limitType string, now time.Time) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(limitType)) {
	case "", "none":
		return "", false
	case "daily":
		return now.Format("2006-01-02"), true
	case "weekly":
		y, w := now.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", y, w), true
	case "permanent":
		return "permanent", true
	default:
		return "", false
	}
}

// normalizeCurrency 归一化商品币种，空值默认金币。
func normalizeCurrency(currency string) string {
	c := strings.ToLower(strings.TrimSpace(currency))
	if c == "" {
		return "gold"
	}
	return c
}

// buildBuyReply 把订单状态转换为 BuyReply，只有 delivered 视为成功。
func buildBuyReply(order *model.Order, duplicate bool) *shopv1.BuyReply {
	if order == nil {
		return &shopv1.BuyReply{Ok: false, Reason: "order not found", Duplicate: duplicate}
	}
	ok := order.Status == model.StatusDelivered
	reason := order.Reason
	if !ok && reason == "" {
		reason = order.Status
	}
	return &shopv1.BuyReply{
		Ok:        ok,
		Reason:    reason,
		OrderId:   order.ID,
		Status:    order.Status,
		ProductId: order.ProductID,
		Currency:  order.Currency,
		Price:     order.Price,
		Duplicate: duplicate,
	}
}

// toOrderReply 将订单模型转换为查询响应。
func toOrderReply(order *model.Order) *shopv1.OrderReply {
	return &shopv1.OrderReply{
		OrderId:    order.ID,
		PlayerId:   order.PlayerID,
		ProductId:  order.ProductID,
		Currency:   order.Currency,
		Price:      order.Price,
		RewardJson: order.RewardJSON,
		Status:     order.Status,
		Reason:     order.Reason,
		CreatedAt:  order.CreatedAt.Unix(),
		UpdatedAt:  order.UpdatedAt.Unix(),
		BizId:      order.BizID,
		RetryCount: int32(order.RetryCount),
	}
}

// limitKey 构造限购快速拒绝计数 key。
func (s *Service) limitKey(playerID int64, productID, periodKey string) string {
	return fmt.Sprintf("shop:limit:%d:%s:%s", playerID, productID, periodKey)
}

// limitCacheTTL 给快速拒绝计数设置周期级 TTL，避免 key 永久残留。
func limitCacheTTL(periodKey string) time.Duration {
	switch {
	case periodKey == "permanent":
		return time.Hour
	case len(periodKey) == 10: // daily: YYYY-MM-DD
		return 24 * time.Hour
	default: // weekly 或其它
		return 7 * 24 * time.Hour
	}
}

// rdbGetInt 读取 Redis 计数，失败返回 0 与错误（调用方决定是否降级）。
func (s *Service) rdbGetInt(ctx context.Context, key string) (int64, error) {
	if s.rdb == nil {
		return 0, redis.Nil
	}
	return s.rdb.Get(ctx, key).Int64()
}

// rdbIncrLimit 增减快速拒绝计数；Redis 异常只忽略，不影响 DB 权威限购。
func (s *Service) rdbIncrLimit(ctx context.Context, key string, delta int64) {
	if s.rdb == nil || delta == 0 {
		return
	}
	val, err := s.rdb.IncrBy(ctx, key, delta).Result()
	if err != nil {
		return
	}
	if val <= 0 {
		_ = s.rdb.Del(ctx, key).Err()
	}
	if delta > 0 && val == delta {
		// 首次写入时设置周期 TTL；周期键里已包含日期/周，过期后 DB 仍为准
		if i := strings.LastIndex(key, ":"); i > 0 {
			_ = s.rdb.Expire(ctx, key, limitCacheTTL(key[i+1:])).Err()
		}
	}
}

// rdbSetLimit 在 DB 判定超限后把 Redis 计数直接置为限购上限，快速拒绝后续请求。
func (s *Service) rdbSetLimit(ctx context.Context, key string, limitCount int64) {
	if s.rdb == nil {
		return
	}
	if i := strings.LastIndex(key, ":"); i > 0 {
		_ = s.rdb.Set(ctx, key, limitCount, limitCacheTTL(key[i+1:])).Err()
	}
}
