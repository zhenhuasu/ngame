// Package repo 提供 payment 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/payment/model"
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
	return r.db.AutoMigrate(&model.Order{}, &model.Callback{})
}

// CreateOrder 写入新订单。
func (r *Repository) CreateOrder(ctx context.Context, o *model.Order) error {
	return r.db.WithContext(ctx).Create(o).Error
}

// GetOrder 查询订单，不存在返回 (nil, nil)。
func (r *Repository) GetOrder(ctx context.Context, orderID string) (*model.Order, error) {
	var o model.Order
	err := r.db.WithContext(ctx).Where("id = ?", orderID).First(&o).Error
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
