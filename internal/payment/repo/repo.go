// Package repo 提供 payment 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/payment/model"
	"ngame/pkg/mysql"
)

// Repository 封装订单与回调表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.Order{}, &model.Callback{}, &model.Refund{})
}

// CreateOrder 写入新订单。
func (r *Repository) CreateOrder(ctx context.Context, o *model.Order) error {
	return r.db.WithContext(ctx).Create(o).Error
}

// GetOrder 查询订单，不存在返回 (nil, nil)。
func (r *Repository) GetOrder(ctx context.Context, orderID string) (*model.Order, error) {
	var o model.Order
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", orderID).First(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// InsertCallback 记录一次回调；若 (order_id, signature) 已存在则返回 inserted=false。
func (r *Repository) InsertCallback(ctx context.Context, cb *model.Callback) (bool, error) {
	res := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(cb)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkPaid 将订单从 created 原子推进到 paid，返回是否推进成功。
func (r *Repository) MarkPaid(ctx context.Context, orderID string, paidAt int64) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("id = ? AND status = ?", orderID, model.StatusCreated).
		Updates(map[string]any{
			"status":     model.StatusPaid,
			"paid_at":    paidAt,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkDelivered 在支付成功事件发布后把订单推进到 delivered。
func (r *Repository) MarkDelivered(ctx context.Context, orderID string) error {
	return r.db.WithContext(ctx).Model(&model.Order{}).
		Where("id = ? AND status = ?", orderID, model.StatusPaid).
		Updates(map[string]any{
			"status":     model.StatusDelivered,
			"updated_at": time.Now(),
		}).Error
}

// ErrRefundStateConflict 表示订单状态不满足退款条件。
var ErrRefundStateConflict = errors.New("payment order state does not allow refund")

// ErrRefundConflict 表示同一订单已有不同 biz_id 的退款单。
var ErrRefundConflict = errors.New("payment refund already exists with different biz_id")

// MarkClosing 将 created 订单原子推进到 closing，作为渠道关单的占位状态。
func (r *Repository) MarkClosing(ctx context.Context, orderID string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("id = ? AND status = ?", orderID, model.StatusCreated).
		Updates(map[string]any{"status": model.StatusClosing, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkClosed 将 closing 订单推进到 closed 终态。
func (r *Repository) MarkClosed(ctx context.Context, orderID string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("id = ? AND status = ?", orderID, model.StatusClosing).
		Updates(map[string]any{"status": model.StatusClosed, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// BeginRefund 原子创建退款单并把订单推进到 refunding；已有同 biz_id 退款单则返回原记录继续处理。
func (r *Repository) BeginRefund(
	ctx context.Context,
	orderID, bizID string,
	build func(order *model.Order) (*model.Refund, error),
) (*model.Refund, bool, error) {
	var refund *model.Refund
	var created bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var order model.Order
		if err := tx.Where("id = ?", orderID).Take(&order).Error; err != nil {
			return err
		}
		var existing model.Refund
		err := tx.Where("order_id = ? OR biz_id = ?", orderID, bizID).Take(&existing).Error
		if err == nil {
			if existing.BizID != bizID || existing.OrderID != orderID {
				return ErrRefundConflict
			}
			// 钱包扣回失败后订单已恢复原状态，重试时需重新占用 refunding 才能完成退款；
			// 若订单状态已被其他操作改变则拒绝，避免在非预期状态上完成退款。
			if existing.Status != model.RefundStatusCompleted && order.Status != model.StatusRefunding {
				prev := existing.PreviousOrderStatus
				if prev == "" {
					prev = model.StatusDelivered
				}
				if order.Status != prev {
					return ErrRefundStateConflict
				}
				res := tx.Model(&model.Order{}).
					Where("id = ? AND status = ?", orderID, prev).
					Updates(map[string]any{"status": model.StatusRefunding, "updated_at": time.Now()})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected == 0 {
					return ErrRefundStateConflict
				}
			}
			refund = &existing
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		switch order.Status {
		case model.StatusPaid, model.StatusDelivered:
		default:
			return ErrRefundStateConflict
		}
		rf, err := build(&order)
		if err != nil {
			return err
		}
		if err := tx.Create(rf).Error; err != nil {
			return err
		}
		res := tx.Model(&model.Order{}).
			Where("id = ? AND status = ?", orderID, order.Status).
			Updates(map[string]any{"status": model.StatusRefunding, "updated_at": time.Now()})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrRefundStateConflict
		}
		refund = rf
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return refund, created, nil
}

// MarkWalletRefunded 记录钱包金币已扣回，后续渠道退款失败重试时跳过钱包步骤。
func (r *Repository) MarkWalletRefunded(ctx context.Context, refundID string) error {
	return r.db.WithContext(ctx).Model(&model.Refund{}).
		Where("refund_id = ?", refundID).
		Updates(map[string]any{"wallet_refunded": true, "updated_at": time.Now()}).Error
}

// CompleteRefund 将退款单置为 completed 并把订单推进到 refunded 终态。
func (r *Repository) CompleteRefund(ctx context.Context, refundID, orderID, channelRefundID string) error {
	now := time.Now()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Refund{}).Where("refund_id = ?", refundID).
			Updates(map[string]any{
				"status":            model.RefundStatusCompleted,
				"channel_refunded":  true,
				"channel_refund_id": channelRefundID,
				"wallet_refunded":   true,
				"error_message":     "",
				"updated_at":        now,
			}).Error; err != nil {
			return err
		}
		res := tx.Model(&model.Order{}).
			Where("id = ? AND status = ?", orderID, model.StatusRefunding).
			Updates(map[string]any{"status": model.StatusRefunded, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrRefundStateConflict
		}
		return nil
	})
}

// FailRefund 记录退款失败原因；restoreOrder=true 时把订单恢复到退款前状态（钱包扣回失败场景）。
func (r *Repository) FailRefund(ctx context.Context, rf *model.Refund, errMsg string, restoreOrder bool) error {
	if len(errMsg) > 255 {
		errMsg = errMsg[:255]
	}
	now := time.Now()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Refund{}).Where("refund_id = ?", rf.RefundID).
			Updates(map[string]any{
				"status":        model.RefundStatusFailed,
				"error_message": errMsg,
				"updated_at":    now,
			}).Error; err != nil {
			return err
		}
		if !restoreOrder {
			return nil
		}
		prev := rf.PreviousOrderStatus
		if prev == "" {
			prev = model.StatusDelivered
		}
		return tx.Model(&model.Order{}).
			Where("id = ? AND status = ?", rf.OrderID, model.StatusRefunding).
			Updates(map[string]any{"status": prev, "updated_at": now}).Error
	})
}
