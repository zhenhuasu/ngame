// Package repo 提供 account 服务的数据访问。
package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"ngame/internal/account/model"
)

// Repository 封装账号表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.Account{})
}

// Create 插入账号。
func (r *Repository) Create(ctx context.Context, acc *model.Account) error {
	return r.db.WithContext(ctx).Create(acc).Error
}

// FindByDeviceID 按设备号查询游客账号。未找到返回 (nil, nil)。
func (r *Repository) FindByDeviceID(ctx context.Context, deviceID string) (*model.Account, error) {
	var acc model.Account
	err := r.db.WithContext(ctx).Where("device_id = ?", deviceID).First(&acc).Error
	return wrapFind(&acc, err)
}

// FindByUsername 按用户名查询账号。未找到返回 (nil, nil)。
func (r *Repository) FindByUsername(ctx context.Context, username string) (*model.Account, error) {
	var acc model.Account
	err := r.db.WithContext(ctx).Where("username = ?", username).First(&acc).Error
	return wrapFind(&acc, err)
}

func wrapFind(acc *model.Account, err error) (*model.Account, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return acc, nil
}
