// Package repo 提供 account 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"ngame/internal/account/model"
	"ngame/pkg/mysql"
)

// 账号绑定相关错误，供服务层映射为 gRPC 状态码。
var (
	// ErrAccountNotFound 表示账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrAccountAlreadyBound 表示账号已绑定用户名，或不是游客账号。
	ErrAccountAlreadyBound = errors.New("account already bound")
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
	err := mysql.Primary(r.db.WithContext(ctx)).Where("device_id = ?", deviceID).First(&acc).Error
	return wrapFind(&acc, err)
}

// FindByUsername 按用户名查询账号。未找到返回 (nil, nil)。
func (r *Repository) FindByUsername(ctx context.Context, username string) (*model.Account, error) {
	var acc model.Account
	err := mysql.Primary(r.db.WithContext(ctx)).Where("username = ?", username).First(&acc).Error
	return wrapFind(&acc, err)
}

// GetByID 按账号 ID 查询账号。未找到返回 (nil, nil)。
func (r *Repository) GetByID(ctx context.Context, id int64) (*model.Account, error) {
	var acc model.Account
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).First(&acc).Error
	return wrapFind(&acc, err)
}

// IncrementSessionVersion 原子递增会话版本，使此前签发的 JWT 全部失效。
// 返回递增后的版本号；账号不存在时 found=false。
func (r *Repository) IncrementSessionVersion(ctx context.Context, playerID int64) (int64, bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Account{}).
		Where("id = ?", playerID).
		Updates(map[string]any{
			"session_version": gorm.Expr("session_version + 1"),
			"updated_at":      time.Now(),
		})
	if res.Error != nil {
		return 0, false, res.Error
	}
	if res.RowsAffected == 0 {
		return 0, false, nil
	}
	var row struct {
		SessionVersion int64 `gorm:"column:session_version"`
	}
	if err := r.db.WithContext(ctx).Model(&model.Account{}).
		Select("session_version").Where("id = ?", playerID).Take(&row).Error; err != nil {
		return 0, false, err
	}
	version := row.SessionVersion
	if version <= 0 {
		version = 1
	}
	return version, true, nil
}

// AdminSetStatus 管理端设置账号封禁状态，返回更新后的账号快照与是否发生状态变化。
//
// 仅在状态实际变化时递增 session_version，使旧 token 立即失效；重复设置同一状态保持幂等，
// 不无谓踢掉正常在线玩家。账号不存在时返回 (nil, false, nil)。
func (r *Repository) AdminSetStatus(ctx context.Context, playerID int64, status int8) (*model.Account, bool, error) {
	var out *model.Account
	changed := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acc model.Account
		if err := tx.Where("id = ?", playerID).First(&acc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if acc.Status == status {
			out = &acc
			return nil
		}
		if err := tx.Model(&model.Account{}).Where("id = ?", playerID).Updates(map[string]any{
			"status":          status,
			"session_version": gorm.Expr("session_version + 1"),
			"updated_at":      time.Now(),
		}).Error; err != nil {
			return err
		}
		// 回读数据库表达式计算后的版本号，避免进程内与 SQL 对旧值归一化不一致。
		if err := tx.Model(&model.Account{}).
			Select("id", "status", "session_version", "mute_until", "updated_at").
			Where("id = ?", playerID).Take(&acc).Error; err != nil {
			return err
		}
		out = &acc
		changed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, changed, nil
}

// AdminSetMute 管理端更新禁言截止时间，返回更新后的账号快照与是否变化。
//
// 禁言只影响聊天能力，不递增 session_version，避免禁言期间正常游戏登录态被强制踢出；
// 账号不存在时返回 (nil, false, nil)。
func (r *Repository) AdminSetMute(ctx context.Context, playerID, muteUntil int64) (*model.Account, bool, error) {
	var out *model.Account
	changed := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var acc model.Account
		if err := tx.Where("id = ?", playerID).First(&acc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if acc.MuteUntil == muteUntil {
			out = &acc
			return nil
		}
		if err := tx.Model(&model.Account{}).Where("id = ?", playerID).Updates(map[string]any{
			"mute_until": muteUntil,
			"updated_at": time.Now(),
		}).Error; err != nil {
			return err
		}
		acc.MuteUntil = muteUntil
		out = &acc
		changed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, changed, nil
}

// BindAccount 将游客账号绑定用户名与密码哈希。
//
// 条件更新 username IS NULL 既防止重复绑定，也保证并发绑定只有一个成功；
// device_id 保留不动，便于游客态设备登录继续识别该账号。
// 用户名唯一冲突由调用方结合 FindByUsername 识别并映射为 AlreadyExists。
func (r *Repository) BindAccount(ctx context.Context, playerID int64, username, passwordHash string) error {
	var acc model.Account
	if err := r.db.WithContext(ctx).Where("id = ?", playerID).First(&acc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrAccountNotFound
		}
		return err
	}
	if acc.DeviceID == nil || (acc.Username != nil && strings.TrimSpace(*acc.Username) != "") {
		return ErrAccountAlreadyBound
	}
	res := r.db.WithContext(ctx).Model(&model.Account{}).
		Where("id = ? AND username IS NULL", playerID).
		Updates(map[string]any{
			"username":      username,
			"password_hash": passwordHash,
			"updated_at":    time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrAccountAlreadyBound
	}
	return nil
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
