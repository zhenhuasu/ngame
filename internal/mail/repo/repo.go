// Package repo 提供 mail 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/mail/model"
	"ngame/pkg/mysql"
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
//
// 迁移后修正两个唯一索引的定义：本地旧数据卷中索引名为 idx_mail_biz /
// idx_player_mail，但列仍是旧的 biz_id / (mail_id, player_id)；需要重建为
// 以 player_id 开头的定义，与模型及 Vitess 分片键保持一致。
func (r *Repository) AutoMigrate() error {
	if err := r.db.AutoMigrate(&model.Mail{}, &model.PlayerMail{}); err != nil {
		return err
	}
	if err := mysql.EnsureIndex(r.db, "mail", "idx_mail_biz",
		[]string{"player_id", "biz_id"},
		"CREATE UNIQUE INDEX idx_mail_biz ON mail (player_id, biz_id)"); err != nil {
		return err
	}
	return mysql.EnsureIndex(r.db, "player_mail", "idx_player_mail",
		[]string{"player_id", "mail_id"},
		"CREATE UNIQUE INDEX idx_player_mail ON player_mail (player_id, mail_id)")
}

// CreateMail 在事务中创建邮件并发给指定玩家，返回邮件 ID。
//
// m.BizID 非空时利用唯一索引保证幂等：同一 biz_id 重复调用返回首次创建的邮件 ID，
// 不会重复生成邮件，也不会重复插入 player_mail。
func (r *Repository) CreateMail(ctx context.Context, playerID int64, m *model.Mail) (int64, error) {
	m.PlayerID = playerID
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(m)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 幂等命中：回查已存在邮件，直接复用
			return tx.Model(&model.Mail{}).
				Where("player_id = ? AND biz_id = ?", playerID, *m.BizID).
				Pluck("id", &m.ID).Error
		}
		pm := &model.PlayerMail{
			MailID:    m.ID,
			PlayerID:  playerID,
			Status:    model.MailUnclaimed,
			UpdatedAt: time.Now(),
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
		Joins("JOIN mail m ON m.id = pm.mail_id AND m.player_id = pm.player_id").
		Where("pm.player_id = ? AND m.player_id = ? AND (m.expire_at = 0 OR m.expire_at > ?)", playerID, playerID, now).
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
	// 带上 player_id 条件既校验归属，也确保 Vitess 路由到同一分片。
	if err := r.db.WithContext(ctx).
		Where("id = ? AND player_id = ?", mailID, playerID).
		First(&m).Error; err != nil {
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

// StartClaim 尝试把邮件从 unclaimed 推进到 claiming，返回推进后的状态。
//
// 只对 unclaimed 做 CAS，避免正常并发请求同时修改状态；
// 但如果状态已经是 claiming/gold_granted（上次领取中途失败），
// 这里返回该状态并允许调用方继续重试——下游 wallet/inventory 的幂等键
// 保证重复执行不会重复发放。
func (r *Repository) StartClaim(ctx context.Context, playerID, mailID int64) (string, error) {
	res := r.db.WithContext(ctx).Model(&model.PlayerMail{}).
		Where("player_id = ? AND mail_id = ? AND (status = ? OR status = '')", playerID, mailID, model.MailUnclaimed).
		Updates(map[string]any{
			"status":     model.MailClaiming,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected > 0 {
		return model.MailClaiming, nil
	}

	var pm model.PlayerMail
	err := r.db.WithContext(ctx).
		Where("player_id = ? AND mail_id = ?", playerID, mailID).
		First(&pm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return pm.Status, nil
}

// SetStatus 更新邮件领取状态。completed 时同时置 claimed=true 供列表展示。
func (r *Repository) SetStatus(ctx context.Context, playerID, mailID int64, status string) error {
	updates := map[string]any{
		"status":     status,
		"updated_at": time.Now(),
	}
	if status == model.MailCompleted {
		updates["claimed"] = true
	}
	return r.db.WithContext(ctx).Model(&model.PlayerMail{}).
		Where("player_id = ? AND mail_id = ?", playerID, mailID).
		Updates(updates).Error
}
