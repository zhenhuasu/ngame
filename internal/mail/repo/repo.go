// Package repo 提供 mail 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"ngame/internal/mail/model"
)

// MailView 是玩家视角的邮件：邮件内容 + 已读/已领状态。
type MailView struct {
	model.Mail
	Read    bool `gorm:"column:is_read"`
	Claimed bool `gorm:"column:claimed"`
}

// Repository 封装邮件相关表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.Mail{}, &model.PlayerMail{})
}

// CreateMail 在事务中创建邮件并发给指定玩家，返回邮件 ID。
func (r *Repository) CreateMail(ctx context.Context, playerID int64, m *model.Mail) (int64, error) {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(m).Error; err != nil {
			return err
		}
		pm := &model.PlayerMail{
			MailID:    m.ID,
			PlayerID:  playerID,
			CreatedAt: time.Now(),
		}
		return tx.Create(pm).Error
	})
	if err != nil {
		return 0, err
	}
	return m.ID, nil
}

// ListByPlayer 查询玩家未过期邮件，按邮件时间倒序。
func (r *Repository) ListByPlayer(ctx context.Context, playerID int64) ([]MailView, error) {
	var views []MailView
	now := time.Now().Unix()
	err := r.db.WithContext(ctx).
		Table("player_mail AS pm").
		Select("m.*, pm.is_read, pm.claimed").
		Joins("JOIN mail m ON m.id = pm.mail_id").
		Where("pm.player_id = ? AND (m.expire_at = 0 OR m.expire_at > ?)", playerID, now).
		Order("pm.id DESC").
		Scan(&views).Error
	return views, err
}

// GetPlayerMail 查询玩家某封邮件的关联记录与邮件内容。
// 不存在时返回 (nil, nil, nil)。
func (r *Repository) GetPlayerMail(ctx context.Context, playerID, mailID int64) (*model.PlayerMail, *model.Mail, error) {
	var pm model.PlayerMail
	err := r.db.WithContext(ctx).
		Where("player_id = ? AND mail_id = ?", playerID, mailID).
		First(&pm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var m model.Mail
	if err := r.db.WithContext(ctx).First(&m, mailID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return &pm, &m, nil
}

// MarkRead 标记邮件已读（幂等）。
func (r *Repository) MarkRead(ctx context.Context, playerID, mailID int64) error {
	return r.db.WithContext(ctx).Model(&model.PlayerMail{}).
		Where("player_id = ? AND mail_id = ?", playerID, mailID).
		Update("is_read", true).Error
}

// MarkClaimed 原子抢占领取权：仅当尚未领取时更新成功。
// 返回 true 表示本次调用获得领取权，防止并发重复发放附件。
func (r *Repository) MarkClaimed(ctx context.Context, playerID, mailID int64) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.PlayerMail{}).
		Where("player_id = ? AND mail_id = ? AND claimed = ?", playerID, mailID, false).
		Update("claimed", true)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// Unclaim 在附件发放失败时回滚领取标记，允许玩家重试。
func (r *Repository) Unclaim(ctx context.Context, playerID, mailID int64) error {
	return r.db.WithContext(ctx).Model(&model.PlayerMail{}).
		Where("player_id = ? AND mail_id = ?", playerID, mailID).
		Update("claimed", false).Error
}
