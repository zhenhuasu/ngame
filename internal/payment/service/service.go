// Package service 实现 payment 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	paymentv1 "ngame/api/gen/go/payment/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/payment/channel"
	"ngame/internal/payment/model"
	"ngame/internal/payment/repo"
	"ngame/pkg/broker"
	"ngame/pkg/event"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/idgen"
)

// product 是商品配置：金额（分）、到账金币与附赠道具。
type product struct {
	ID        string
	Amount    int64
	Gold      int64
	ItemID    int32
	ItemCount int64
}

// products 是内置商品表。生产应迁移到配置中心/商品表。
var products = map[string]product{
	"gold_100": {ID: "gold_100", Amount: 600, Gold: 100, ItemID: 1, ItemCount: 1},
	"gold_500": {ID: "gold_500", Amount: 3000, Gold: 500, ItemID: 1, ItemCount: 5},
}

// Service 实现 payment.v1.Payment 服务。
type Service struct {
	paymentv1.UnimplementedPaymentServer

	repo    *repo.Repository
	channel channel.Channel
	mq      broker.Broker
	wallet  walletv1.WalletClient
	ids     *idgen.Snowflake
	logger  *zap.Logger
}

// New 构造 payment 服务。wallet 用于支付成功后直接入账金币（以订单号为幂等键）。
func New(r *repo.Repository, ch channel.Channel, mq broker.Broker, ids *idgen.Snowflake, wallet walletv1.WalletClient, logger *zap.Logger) *Service {
	return &Service{repo: r, channel: ch, mq: mq, wallet: wallet, ids: ids, logger: logger}
}

// CreateOrder 创建充值订单，初始状态 created。
func (s *Service) CreateOrder(ctx context.Context, req *paymentv1.CreateOrderRequest) (*paymentv1.OrderReply, error) {
	if req.GetPlayerId() <= 0 || req.GetProductId() == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id and product_id required")
	}
	p, ok := products[req.GetProductId()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unknown product")
	}
	now := time.Now()
	o := &model.Order{
		ID:        "P" + strconv.FormatInt(s.ids.Next(), 10),
		PlayerID:  req.GetPlayerId(),
		ProductID: p.ID,
		Amount:    p.Amount,
		Gold:      p.Gold,
		ItemID:    p.ItemID,
		ItemCount: p.ItemCount,
		Status:    model.StatusCreated,
		Channel:   s.channel.Name(),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.repo.CreateOrder(ctx, o); err != nil {
		return nil, errs.Internal(ctx, s.logger, "create order failed", err)
	}
	return toPB(o), nil
}

// Notify 处理渠道回调：验签 → 金额核对 → 回调去重 → 状态推进 → 发布支付成功事件。
//
// 幂等策略：
//   - 先记录回调签名 (order_id, signature) 唯一，重复回调直接按当前状态返回；
//   - 订单已 paid 但上次事件发布失败时，本次回调会重试发布并推进到 delivered。
func (s *Service) Notify(ctx context.Context, req *paymentv1.NotifyRequest) (*paymentv1.NotifyReply, error) {
	if req.GetOrderId() == "" || req.GetSignature() == "" {
		return nil, status.Error(codes.InvalidArgument, "order_id and signature required")
	}
	o, err := s.repo.GetOrder(ctx, req.GetOrderId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load order failed", err)
	}
	if o == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}

	// 验签与金额核对必须在任何状态变更之前完成
	if err := s.channel.Verify(o.ID, req.GetAmount(), req.GetSignature()); err != nil {
		s.logger.Warn("invalid payment notify signature",
			zap.String("order_id", o.ID), zap.Error(err))
		return nil, status.Error(codes.InvalidArgument, "invalid signature")
	}
	if req.GetAmount() != o.Amount {
		return nil, status.Error(codes.InvalidArgument, "amount mismatch")
	}

	// 已支付：可能是上次入账/事件发布失败后的重试，也可能只是重复通知。
	// 金币入账与事件发布都是幂等的，因此 paid 状态可以安全重放。
	if o.Status == model.StatusPaid || o.Status == model.StatusDelivered {
		if o.Status == model.StatusPaid {
			if err := s.creditGold(ctx, o); err != nil {
				s.logger.Error("credit gold for paid order", zap.String("order_id", o.ID), zap.Error(err))
				return nil, status.Error(codes.Unavailable, "credit gold failed")
			}
			if err := s.publishSucceeded(ctx, o); err != nil {
				return nil, status.Error(codes.Unavailable, "publish payment event failed")
			}
			if err := s.repo.MarkDelivered(ctx, o.ID); err != nil {
				return nil, errs.Internal(ctx, s.logger, "mark delivered failed", err)
			}
			o.Status = model.StatusDelivered
		}
		return &paymentv1.NotifyReply{Ok: true, Status: o.Status}, nil
	}
	if o.Status != model.StatusCreated {
		return &paymentv1.NotifyReply{Ok: false, Status: o.Status, Reason: "order not payable"}, nil
	}

	now := time.Now()
	sig := req.GetSignature()
	inserted, err := s.repo.InsertCallback(ctx, &model.Callback{
		OrderID:   o.ID,
		Channel:   s.channel.Name(),
		Signature: sig,
		Payload:   strconv.FormatInt(req.GetAmount(), 10),
		CreatedAt: now,
	})
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "save callback failed", err)
	}
	if !inserted {
		// 重复回调：以数据库当前订单状态为准
		latest, err := s.repo.GetOrder(ctx, o.ID)
		if err != nil || latest == nil {
			if err == nil {
				err = fmt.Errorf("order %s not found after reload", o.ID)
			}
			return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
		}
		return &paymentv1.NotifyReply{Ok: true, Status: latest.Status}, nil
	}

	okPaid, err := s.repo.MarkPaid(ctx, o.ID, now.Unix())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "mark order paid failed", err)
	}
	if !okPaid {
		latest, err := s.repo.GetOrder(ctx, o.ID)
		if err != nil || latest == nil {
			if err == nil {
				err = fmt.Errorf("order %s not found after reload", o.ID)
			}
			return nil, errs.Internal(ctx, s.logger, "reload order failed", err)
		}
		return &paymentv1.NotifyReply{Ok: true, Status: latest.Status}, nil
	}
	o.Status = model.StatusPaid
	o.PaidAt = now.Unix()

	// 金币直接进入 wallet 账本（biz_type=payment, biz_id=orderID），幂等可重试；
	// 之后的事件只驱动附赠道具邮件。入账或发布失败时订单保持 paid，
	// 回调重试会走上面的 paid 分支补做。
	if err := s.creditGold(ctx, o); err != nil {
		s.logger.Error("credit gold for order", zap.String("order_id", o.ID), zap.Error(err))
		return nil, status.Error(codes.Unavailable, "credit gold failed")
	}
	if err := s.publishSucceeded(ctx, o); err != nil {
		s.logger.Error("publish payment.succeeded", zap.String("order_id", o.ID), zap.Error(err))
		return nil, status.Error(codes.Unavailable, "publish payment event failed")
	}
	if err := s.repo.MarkDelivered(ctx, o.ID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "mark delivered failed", err)
	}
	o.Status = model.StatusDelivered
	return &paymentv1.NotifyReply{Ok: true, Status: o.Status}, nil
}

// MockPay 仅用于 Mock 渠道联调：校验订单归属后由服务端签名并复用 Notify 流程。
func (s *Service) MockPay(ctx context.Context, req *paymentv1.MockPayRequest) (*paymentv1.NotifyReply, error) {
	if s.channel.Name() != "mock" {
		return nil, status.Error(codes.FailedPrecondition, "mock pay disabled for current channel")
	}
	if req.GetOrderId() == "" || req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "order_id and player_id required")
	}
	o, err := s.repo.GetOrder(ctx, req.GetOrderId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load order failed", err)
	}
	if o == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	if o.PlayerID != req.GetPlayerId() {
		return nil, status.Error(codes.PermissionDenied, "order not owned by player")
	}
	sig := s.channel.Sign(o.ID, o.Amount)
	return s.Notify(ctx, &paymentv1.NotifyRequest{
		OrderId:   o.ID,
		Amount:    o.Amount,
		Signature: sig,
	})
}

// GetOrder 查询订单，仅允许订单所属玩家访问。
func (s *Service) GetOrder(ctx context.Context, req *paymentv1.GetOrderRequest) (*paymentv1.OrderReply, error) {
	if req.GetOrderId() == "" || req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "order_id and player_id required")
	}
	o, err := s.repo.GetOrder(ctx, req.GetOrderId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "load order failed", err)
	}
	if o == nil {
		return nil, status.Error(codes.NotFound, "order not found")
	}
	if o.PlayerID != req.GetPlayerId() {
		return nil, status.Error(codes.PermissionDenied, "order not owned by player")
	}
	return toPB(o), nil
}

// creditGold 把订单金币幂等入账 wallet 账本。
// 币值已在验签通过后确认，重复回调/重试由 (player_id, payment, orderID) 唯一流水去重。
func (s *Service) creditGold(ctx context.Context, o *model.Order) error {
	if s.wallet == nil || o.Gold <= 0 {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
		PlayerId: o.PlayerID,
		Amount:   o.Gold,
		BizType:  "payment",
		BizId:    o.ID,
	})
	return err
}

// publishSucceeded 发布支付成功事件，由 mail 服务消费发放附赠道具邮件（金币已直接入账钱包）。
func (s *Service) publishSucceeded(ctx context.Context, o *model.Order) error {
	if s.mq == nil {
		return nil
	}
	payload, err := json.Marshal(event.PaymentSucceeded{
		EventID:   "payment:" + o.ID,
		OrderID:   o.ID,
		PlayerID:  o.PlayerID,
		ProductID: o.ProductID,
		Amount:    o.Amount,
		Gold:      o.Gold,
		ItemID:    o.ItemID,
		ItemCount: o.ItemCount,
		PaidAt:    o.PaidAt,
	})
	if err != nil {
		return err
	}
	return s.mq.Publish(ctx, event.SubjectPaymentSuccess, strconv.FormatInt(o.PlayerID, 10), payload)
}

func toPB(o *model.Order) *paymentv1.OrderReply {
	return &paymentv1.OrderReply{
		OrderId:   o.ID,
		PlayerId:  o.PlayerID,
		ProductId: o.ProductID,
		Amount:    o.Amount,
		Gold:      o.Gold,
		Status:    o.Status,
		Channel:   o.Channel,
		CreatedAt: o.CreatedAt.Unix(),
		PaidAt:    o.PaidAt,
		ItemId:    o.ItemID,
		ItemCount: o.ItemCount,
	}
}
