package service

import (
	"context"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/model"
	"ngame/internal/admin/repo"
	"ngame/pkg/grpcx/errs"
)

const (
	// refundListDefaultLimit / refundListMaxLimit 限制退款单分页条数。
	refundListDefaultLimit = 20
	refundListMaxLimit     = 100
)

// ListRefunds 分页查询商店与充值退款单，支持按类型、玩家、订单号与状态筛选。
//
// 两类退款单分属不同 keyspace，未指定 order_type 时分别查询后在服务端按创建时间倒序合并；
// 退款单量级远低于订单量，此实现避免引入跨库 join。
func (s *Service) ListRefunds(ctx context.Context, req *adminv1.AdminListRefundsRequest) (*adminv1.AdminListRefundsReply, error) {
	if err := s.authorizeMeta(ctx, req.GetAudit(), permOrderRead); err != nil {
		return nil, err
	}
	orderType := strings.ToLower(strings.TrimSpace(req.GetOrderType()))
	if orderType != "" && orderType != "shop" && orderType != "payment" {
		return nil, status.Error(codes.InvalidArgument, "order_type must be shop/payment or empty")
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = refundListDefaultLimit
	}
	if limit > refundListMaxLimit {
		limit = refundListMaxLimit
	}
	offset := int(req.GetOffset())
	if offset < 0 {
		return nil, status.Error(codes.InvalidArgument, "offset must be non-negative")
	}
	filter := repo.RefundFilter{
		PlayerID: req.GetPlayerId(), OrderID: strings.TrimSpace(req.GetOrderId()),
		Status: strings.TrimSpace(req.GetStatus()), Offset: offset, Limit: limit,
	}
	if req.GetPlayerId() < 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id must be non-negative")
	}
	if orderType == "shop" {
		rows, total, err := s.repo.ListShopRefunds(ctx, filter)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "list shop refunds failed", err)
		}
		reply := &adminv1.AdminListRefundsReply{Total: int32(total)}
		for i := range rows {
			reply.Refunds = append(reply.Refunds, shopRefundRecord(&rows[i]))
		}
		return reply, nil
	}
	if orderType == "payment" {
		rows, total, err := s.repo.ListPaymentRefunds(ctx, filter)
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "list payment refunds failed", err)
		}
		reply := &adminv1.AdminListRefundsReply{Total: int32(total)}
		for i := range rows {
			reply.Refunds = append(reply.Refunds, paymentRefundRecord(&rows[i]))
		}
		return reply, nil
	}
	// order_type 为空时合并两类退款单：各自取 offset+limit 条足以覆盖合并后的目标页。
	mergedFilter := filter
	mergedFilter.Offset = 0
	mergedFilter.Limit = offset + limit
	shopRows, shopTotal, err := s.repo.ListShopRefunds(ctx, mergedFilter)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list shop refunds failed", err)
	}
	payRows, payTotal, err := s.repo.ListPaymentRefunds(ctx, mergedFilter)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "list payment refunds failed", err)
	}
	records := make([]*adminv1.AdminRefundRecord, 0, len(shopRows)+len(payRows))
	for i := range shopRows {
		records = append(records, shopRefundRecord(&shopRows[i]))
	}
	for i := range payRows {
		records = append(records, paymentRefundRecord(&payRows[i]))
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].GetCreatedAt() != records[j].GetCreatedAt() {
			return records[i].GetCreatedAt() > records[j].GetCreatedAt()
		}
		return records[i].GetRefundId() > records[j].GetRefundId()
	})
	if offset >= len(records) {
		return &adminv1.AdminListRefundsReply{Total: int32(shopTotal + payTotal)}, nil
	}
	records = records[offset:]
	if len(records) > limit {
		records = records[:limit]
	}
	return &adminv1.AdminListRefundsReply{Refunds: records, Total: int32(shopTotal + payTotal)}, nil
}

// shopRefundRecord 将商店退款只读投影转换为管理端通用退款记录。
func shopRefundRecord(r *model.ShopRefundRead) *adminv1.AdminRefundRecord {
	return &adminv1.AdminRefundRecord{
		RefundId:            r.RefundID,
		OrderType:           "shop",
		OrderId:             r.OrderID,
		PlayerId:            r.PlayerID,
		BizId:               r.BizID,
		Amount:              r.Amount,
		Currency:            r.Currency,
		Status:              r.Status,
		PreviousOrderStatus: r.PreviousOrderStatus,
		Reason:              r.Reason,
		Operator:            r.Operator,
		ApprovalId:          r.ApprovalID,
		RewardRecoveryJson:  r.RewardRecoveryJSON,
		CostJson:            r.CostJSON,
		ErrorMessage:        r.ErrorMessage,
		CreatedAt:           unixOrZero(r.CreatedAt),
		UpdatedAt:           unixOrZero(r.UpdatedAt),
	}
}

// paymentRefundRecord 将充值退款只读投影转换为管理端通用退款记录。
func paymentRefundRecord(r *model.PaymentRefundRead) *adminv1.AdminRefundRecord {
	return &adminv1.AdminRefundRecord{
		RefundId:            r.RefundID,
		OrderType:           "payment",
		OrderId:             r.OrderID,
		PlayerId:            r.PlayerID,
		BizId:               r.BizID,
		Amount:              r.Amount,
		Status:              r.Status,
		PreviousOrderStatus: r.PreviousOrderStatus,
		Reason:              r.Reason,
		Operator:            r.Operator,
		ApprovalId:          r.ApprovalID,
		WalletRefunded:      r.WalletRefunded,
		ChannelRefunded:     r.ChannelRefunded,
		ChannelRefundId:     r.ChannelRefundID,
		ItemRecoveryJson:    r.ItemRecoveryJSON,
		ErrorMessage:        r.ErrorMessage,
		CreatedAt:           unixOrZero(r.CreatedAt),
		UpdatedAt:           unixOrZero(r.UpdatedAt),
	}
}
