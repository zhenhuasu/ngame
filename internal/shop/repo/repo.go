// Package repo 提供 shop 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/shop/model"
	"ngame/pkg/mysql"
)

// ErrLimitExceeded 表示限购额度不足；事务会回滚，订单与限购计数均不落库。
var ErrLimitExceeded = errors.New("shop purchase limit exceeded")

// Repository 封装商店订单与限购表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移商店表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.Order{}, &model.PurchaseLimit{}, &model.Refund{})
}

// GetOrder 按 (player_id, order_id) 查询订单，不存在返回 (nil, nil)。
// 同时按 player_id 查询避免玩家越权读取他人订单。
func (r *Repository) GetOrder(ctx context.Context, playerID int64, orderID string) (*model.Order, error) {
	var o model.Order
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND id = ?", playerID, orderID).
		First(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// GetOrderByBiz 按 (player_id, biz_id) 查询订单，用于客户端幂等重放。
func (r *Repository) GetOrderByBiz(ctx context.Context, playerID int64, bizID string) (*model.Order, error) {
	var o model.Order
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND biz_id = ?", playerID, bizID).
		First(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// ReserveAndCreateOrder 在同一事务内创建订单并占用限购额度。
//
// 先以 (player_id, biz_id) 唯一键插入订单：冲突说明同一幂等键已创建过订单，
// 直接返回已有订单（created=false）。限购计数用 SELECT ... FOR UPDATE 串行化，
// 超限时返回 ErrLimitExceeded 并回滚订单插入；并发首次插入同一限购行由唯一主键兜底。
func (r *Repository) ReserveAndCreateOrder(
	ctx context.Context,
	order *model.Order,
	limited bool,
	limitCount int32,
) (created bool, existing *model.Order, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(order)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var o model.Order
			if err := tx.Where("player_id = ? AND biz_id = ?", order.PlayerID, order.BizID).First(&o).Error; err != nil {
				return err
			}
			existing = &o
			return nil
		}
		if !limited || limitCount <= 0 {
			created = true
			return nil
		}
		now := time.Now()
		var lim model.PurchaseLimit
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("player_id = ? AND product_id = ? AND period_key = ?",
				order.PlayerID, order.ProductID, order.LimitPeriod).
			First(&lim).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			row := model.PurchaseLimit{
				PlayerID: order.PlayerID, ProductID: order.ProductID,
				PeriodKey: order.LimitPeriod, Used: 1, UpdatedAt: now,
			}
			ins := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if ins.Error != nil {
				return ins.Error
			}
			if ins.RowsAffected == 0 {
				// 并发请求刚插入同一限购行，改为加锁后累加
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
					Where("player_id = ? AND product_id = ? AND period_key = ?",
						order.PlayerID, order.ProductID, order.LimitPeriod).
					First(&lim).Error; err != nil {
					return err
				}
				if lim.Used >= limitCount {
					return ErrLimitExceeded
				}
				if err := tx.Model(&model.PurchaseLimit{}).
					Where("player_id = ? AND product_id = ? AND period_key = ?",
						order.PlayerID, order.ProductID, order.LimitPeriod).
					Updates(map[string]any{"used": gorm.Expr("used + 1"), "updated_at": now}).Error; err != nil {
					return err
				}
			}
		case err != nil:
			return err
		default:
			if lim.Used >= limitCount {
				return ErrLimitExceeded
			}
			if err := tx.Model(&model.PurchaseLimit{}).
				Where("player_id = ? AND product_id = ? AND period_key = ?",
					order.PlayerID, order.ProductID, order.LimitPeriod).
				Updates(map[string]any{"used": gorm.Expr("used + 1"), "updated_at": now}).Error; err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return created, existing, nil
}

// MarkCharged 将订单从 created 原子推进到 charged。
// 返回 false 表示状态已被并发请求推进或订单不存在。
func (r *Repository) MarkCharged(ctx context.Context, playerID int64, orderID string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, model.StatusCharging).
		Updates(map[string]any{
			"status":      model.StatusCharged,
			"reason":      "",
			"updated_at":  time.Now(),
			"retry_count": 0,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkDelivered 将订单从 charged 原子推进到 delivered。
func (r *Repository) MarkDelivered(ctx context.Context, playerID int64, orderID string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, model.StatusCharged).
		Updates(map[string]any{
			"status":     model.StatusDelivered,
			"reason":     "",
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkFailed 将 created/charged 订单标记为 failed 终态，返回是否发生状态迁移。
func (r *Repository) MarkFailed(ctx context.Context, playerID int64, orderID, reason string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status IN ?", playerID, orderID,
			[]string{model.StatusCreated, model.StatusCharging, model.StatusCharged}).
		Updates(map[string]any{
			"status":     model.StatusFailed,
			"reason":     reason,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkClosed 将超时未扣款的 created 订单关闭为 closed 终态。
func (r *Repository) MarkClosed(ctx context.Context, playerID int64, orderID, reason string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, model.StatusCreated).
		Updates(map[string]any{
			"status":     model.StatusClosed,
			"reason":     reason,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// IncRetry 记录一次处理失败并刷新 updated_at，返回最新重试次数。
//
// 补偿扫描读取该计数判断是否达到上限，只更新仍在进行中的订单。
func (r *Repository) IncRetry(ctx context.Context, playerID int64, orderID, reason string) (int32, error) {
	now := time.Now()
	if err := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status IN ?", playerID, orderID,
			[]string{model.StatusCreated, model.StatusCharging, model.StatusCharged}).
		Updates(map[string]any{
			"retry_count": gorm.Expr("retry_count + 1"),
			"reason":      reason,
			"updated_at":  now,
		}).Error; err != nil {
		return 0, err
	}
	var o model.Order
	if err := r.db.WithContext(ctx).
		Where("player_id = ? AND id = ?", playerID, orderID).
		First(&o).Error; err != nil {
		return 0, err
	}
	return o.RetryCount, nil
}

// ReleaseLimit 归还一次限购额度（失败/关闭订单时调用），下限为 0。
// 调用方通过 MarkFailed/MarkClosed 的返回值保证每个订单只归还一次。
func (r *Repository) ReleaseLimit(ctx context.Context, playerID int64, productID, periodKey string) error {
	if periodKey == "" {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.PurchaseLimit{}).
		Where("player_id = ? AND product_id = ? AND period_key = ?", playerID, productID, periodKey).
		Updates(map[string]any{
			"used":       gorm.Expr("CASE WHEN used > 0 THEN used - 1 ELSE 0 END"),
			"updated_at": time.Now(),
		}).Error
}

// ListUsedLimits 返回玩家全部限购计数行，供 ListProducts 计算剩余次数。
func (r *Repository) ListUsedLimits(ctx context.Context, playerID int64) ([]model.PurchaseLimit, error) {
	var rows []model.PurchaseLimit
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).Find(&rows).Error
	return rows, err
}

// ListStaleOrders 扫描指定状态且 updated_at 早于 before 的订单，按最早更新排序。
// 供后台补偿循环使用，限制批量避免单次扫描占用过多连接。
func (r *Repository) ListStaleOrders(ctx context.Context, status string, before time.Time, limit int) ([]model.Order, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []model.Order
	err := r.db.WithContext(ctx).
		Where("status = ? AND updated_at < ?", status, before).
		Order("updated_at ASC").
		Limit(limit).
		Find(&rows).Error
	return rows, err
}

// ErrRefundStateConflict 表示订单当前状态不满足退款前置条件。
var ErrRefundStateConflict = errors.New("shop order state does not allow refund")

// ErrRefundConflict 表示同一订单已存在不同 biz_id 的退款单。
var ErrRefundConflict = errors.New("shop refund already exists with different biz_id")

// ErrOrderNotFound 表示按分片键未查询到订单。
var ErrOrderNotFound = errors.New("shop order not found")

// MarkCharging 将 created 订单占位到 charging，防止扣款期间被管理端并发关单。
func (r *Repository) MarkCharging(ctx context.Context, playerID int64, orderID string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Order{}).
		Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, model.StatusCreated).
		Updates(map[string]any{
			"status":     model.StatusCharging,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetRefundByOrder 按 (player_id, order_id) 查询退款单，不存在返回 (nil, nil)。
func (r *Repository) GetRefundByOrder(ctx context.Context, playerID int64, orderID string) (*model.Refund, error) {
	var rf model.Refund
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND order_id = ?", playerID, orderID).Take(&rf).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rf, nil
}

// BeginRefund 原子地创建退款单并将订单推进到 refunding；已有同 biz_id 退款单则返回该单据。
//
// build 回调基于事务内读取到的最新订单状态构造退款单，保证 previous_order_status 准确；
// 订单状态迁移与退款单插入在同一事务，任一步失败整体回滚，避免出现无订单状态的孤儿退款单。
func (r *Repository) BeginRefund(
	ctx context.Context,
	playerID int64,
	orderID, bizID string,
	build func(order *model.Order) (*model.Refund, error),
) (refund *model.Refund, created bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var order model.Order
		if e := tx.Where("player_id = ? AND id = ?", playerID, orderID).Take(&order).Error; e != nil {
			if errors.Is(e, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return e
		}
		// 先按订单或 biz_id 查找已有退款单，保证同 biz_id 重放幂等、不同 biz_id 拒绝。
		var existing model.Refund
		e := tx.Where("player_id = ? AND (order_id = ? OR biz_id = ?)", playerID, orderID, bizID).
			Take(&existing).Error
		if e == nil {
			if existing.BizID != bizID || existing.OrderID != orderID {
				return ErrRefundConflict
			}
			// 失败后重试时重新占用 refunding，保证 CompleteRefund 能把订单推进到 refunded；
			// 若订单在此期间被改为其他状态则拒绝，避免在非原状态上完成退款。
			if existing.Status != model.RefundStatusCompleted && order.Status != model.StatusRefunding {
				prev := existing.PreviousOrderStatus
				if prev == "" {
					prev = model.StatusDelivered
				}
				if order.Status != prev {
					return ErrRefundStateConflict
				}
				res := tx.Model(&model.Order{}).
					Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, prev).
					Updates(map[string]any{
						"status":     model.StatusRefunding,
						"reason":     "refund processing",
						"updated_at": time.Now(),
					})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected == 0 {
					return ErrRefundStateConflict
				}
			}
			refund = &existing
			created = false
			return nil
		}
		if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		switch order.Status {
		case model.StatusCharged, model.StatusDelivered, model.StatusFailed:
		default:
			return ErrRefundStateConflict
		}
		rf, e := build(&order)
		if e != nil {
			return e
		}
		if e := tx.Create(rf).Error; e != nil {
			return e
		}
		res := tx.Model(&model.Order{}).
			Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, order.Status).
			Updates(map[string]any{
				"status":     model.StatusRefunding,
				"reason":     "refund processing",
				"updated_at": time.Now(),
			})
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

// CompleteRefund 将退款单推进到 completed 并把订单置为 refunded 终态。
func (r *Repository) CompleteRefund(ctx context.Context, playerID int64, refundID, orderID string) error {
	now := time.Now()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Refund{}).
			Where("player_id = ? AND refund_id = ?", playerID, refundID).
			Updates(map[string]any{
				"status":        model.RefundStatusCompleted,
				"error_message": "",
				"updated_at":    now,
			}).Error; err != nil {
			return err
		}
		res := tx.Model(&model.Order{}).
			Where("player_id = ? AND id = ? AND status = ?", playerID, orderID, model.StatusRefunding).
			Updates(map[string]any{
				"status":     model.StatusRefunded,
				"reason":     "refunded",
				"updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrRefundStateConflict
		}
		return nil
	})
}

// FailRefund 记录退款失败并把订单恢复到退款前状态，允许同一 biz_id 重试时继续处理。
func (r *Repository) FailRefund(ctx context.Context, rf *model.Refund, errMsg string) error {
	if len(errMsg) > 255 {
		errMsg = errMsg[:255]
	}
	now := time.Now()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Refund{}).
			Where("player_id = ? AND refund_id = ?", rf.PlayerID, rf.RefundID).
			Updates(map[string]any{
				"status":        model.RefundStatusFailed,
				"error_message": errMsg,
				"updated_at":    now,
			}).Error; err != nil {
			return err
		}
		prev := rf.PreviousOrderStatus
		if prev == "" {
			prev = model.StatusDelivered
		}
		return tx.Model(&model.Order{}).
			Where("player_id = ? AND id = ? AND status = ?", rf.PlayerID, rf.OrderID, model.StatusRefunding).
			Updates(map[string]any{
				"status":     prev,
				"reason":     errMsg,
				"updated_at": now,
			}).Error
	})
}
