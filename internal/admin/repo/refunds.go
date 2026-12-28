package repo

import (
	"context"

	"ngame/internal/admin/model"
)

// RefundFilter 是管理端退款单分页筛选条件。
//
// PlayerID 大于 0 时放在查询首条件，保证 shop_refund 在 Vitess 下按分片键精确路由；
// 未指定玩家时属于低频运营查询，允许 scatter 到所有分片。
type RefundFilter struct {
	PlayerID int64
	OrderID  string
	Status   string
	Offset   int
	Limit    int
}

// ListShopRefunds 分页查询商店退款单（player_sharded.shop_refund）及总数。
func (r *Repository) ListShopRefunds(ctx context.Context, f RefundFilter) ([]model.ShopRefundRead, int64, error) {
	q := r.primary.WithContext(ctx).Model(&model.ShopRefundRead{})
	if f.PlayerID > 0 {
		q = q.Where("player_id = ?", f.PlayerID)
	}
	if f.OrderID != "" {
		q = q.Where("order_id = ?", f.OrderID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.ShopRefundRead
	if err := q.Order("created_at DESC, refund_id DESC").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ListPaymentRefunds 分页查询充值退款单（global.payment_refund）及总数。
func (r *Repository) ListPaymentRefunds(ctx context.Context, f RefundFilter) ([]model.PaymentRefundRead, int64, error) {
	q := r.global.WithContext(ctx).Model(&model.PaymentRefundRead{})
	if f.PlayerID > 0 {
		q = q.Where("player_id = ?", f.PlayerID)
	}
	if f.OrderID != "" {
		q = q.Where("order_id = ?", f.OrderID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.PaymentRefundRead
	if err := q.Order("created_at DESC, refund_id DESC").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}
