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
//
// 个人邮件与全服邮件领取状态位于玩家分片库（db），全服邮件/公告位于
// global keyspace（global）；本地单库部署时两者指向同一连接。
type Repository struct {
	db     *gorm.DB
	global *gorm.DB
}

// New 创建 Repository，global 与玩家库复用同一连接（本地单库/单测）。
func New(db *gorm.DB) *Repository {
	return NewWithGlobal(db, db)
}

// NewWithGlobal 创建 Repository；global 为空时回退到玩家库连接。
func NewWithGlobal(db, global *gorm.DB) *Repository {
	if global == nil {
		global = db
	}
	return &Repository{db: db, global: global}
}

// AutoMigrate 自动迁移表结构。
//
// 迁移后修正两个唯一索引的定义：本地旧数据卷中索引名为 idx_mail_biz /
// idx_player_mail，但列仍是旧的 biz_id / (mail_id, player_id)；需要重建为
// 以 player_id 开头的定义，与模型及 Vitess 分片键保持一致。
// 全服邮件与公告位于 global keyspace，global_mail_claim 位于玩家分片库。
func (r *Repository) AutoMigrate() error {
	if err := r.db.AutoMigrate(&model.Mail{}, &model.PlayerMail{}, &model.GlobalMailClaim{}); err != nil {
		return err
	}
	if r.global != r.db {
		if err := r.global.AutoMigrate(&model.GlobalMail{}, &model.Announcement{}); err != nil {
			return err
		}
	} else if err := r.db.AutoMigrate(&model.GlobalMail{}, &model.Announcement{}); err != nil {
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

// ListByPlayer 查询玩家未过期个人邮件，按邮件创建时间倒序。
func (r *Repository) ListByPlayer(ctx context.Context, playerID int64) ([]MailView, error) {
	var views []MailView
	now := time.Now().Unix()
	err := r.db.WithContext(ctx).
		Table("player_mail AS pm").
		Select("m.*, pm.is_read, pm.claimed").
		Joins("JOIN mail m ON m.id = pm.mail_id AND m.player_id = pm.player_id").
		Where("pm.player_id = ? AND m.player_id = ? AND (m.expire_at = 0 OR m.expire_at > ?)", playerID, playerID, now).
		Order("m.created_at DESC, m.id DESC").
		Scan(&views).Error
	return views, err
}

// GetPlayerMail 查询玩家某封邮件的关联记录与邮件内容。
// 不存在时返回 (nil, nil, nil)。
func (r *Repository) GetPlayerMail(ctx context.Context, playerID, mailID int64) (*model.PlayerMail, *model.Mail, error) {
	var pm model.PlayerMail
	err := mysql.Primary(r.db.WithContext(ctx)).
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
	if err := mysql.Primary(r.db.WithContext(ctx)).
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

// ListActiveGlobalMails 查询当前时间窗内生效的全服邮件（不按 Region 过滤）。
//
// Region 过滤在服务层做，使同一份缓存可服务所有 Region 玩家；
// 时间窗口由缓存 TTL 与读取时的二次校验共同保证。
func (r *Repository) ListActiveGlobalMails(ctx context.Context, now int64) ([]model.GlobalMail, error) {
	var rows []model.GlobalMail
	err := r.global.WithContext(ctx).
		Where("status = ? AND (start_at = 0 OR start_at <= ?) AND (expire_at = 0 OR expire_at > ?)",
			model.GlobalMailActive, now, now).
		Order("created_at DESC, id DESC").
		Find(&rows).Error
	return rows, err
}

// GetGlobalMail 按 ID 查询全服邮件；不存在返回 (nil, nil)。
func (r *Repository) GetGlobalMail(ctx context.Context, id int64) (*model.GlobalMail, error) {
	var m model.GlobalMail
	err := mysql.Primary(r.global.WithContext(ctx)).Where("id = ?", id).First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// CreateGlobalMail 写入全服邮件（global keyspace）。
func (r *Repository) CreateGlobalMail(ctx context.Context, m *model.GlobalMail) error {
	return r.global.WithContext(ctx).Create(m).Error
}

// ListGlobalClaims 查询玩家全部全服邮件领取/已读状态。
func (r *Repository) ListGlobalClaims(ctx context.Context, playerID int64) ([]model.GlobalMailClaim, error) {
	var rows []model.GlobalMailClaim
	err := r.db.WithContext(ctx).
		Where("player_id = ?", playerID).
		Order("global_mail_id ASC").
		Find(&rows).Error
	return rows, err
}

// MarkGlobalMailRead 标记全服邮件已读；懒创建领取状态行，已存在时仅更新已读位。
func (r *Repository) MarkGlobalMailRead(ctx context.Context, playerID, globalMailID int64, now time.Time) error {
	row := &model.GlobalMailClaim{
		PlayerID:     playerID,
		GlobalMailID: globalMailID,
		Read:         true,
		Status:       model.GlobalClaimUnclaimed,
		UpdatedAt:    now,
		CreatedAt:    now,
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "player_id"}, {Name: "global_mail_id"}},
		DoUpdates: clause.Assignments(map[string]any{"is_read": true, "updated_at": now}),
	}).Create(row).Error
}

// StartGlobalClaim 尝试把全服邮件状态从 unclaimed 推进到 claiming。
//
// 返回推进后的状态（claiming/completed，或空串表示无权限/未找到）。
// 与个人邮件一致，处于 claiming 的失败中断记录允许重试，由下游幂等键防重复发放。
func (r *Repository) StartGlobalClaim(ctx context.Context, playerID, globalMailID int64) (string, error) {
	now := time.Now()
	row := &model.GlobalMailClaim{
		PlayerID:     playerID,
		GlobalMailID: globalMailID,
		Status:       model.GlobalClaimUnclaimed,
		UpdatedAt:    now,
		CreatedAt:    now,
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
		return "", err
	}
	res := r.db.WithContext(ctx).Model(&model.GlobalMailClaim{}).
		Where("player_id = ? AND global_mail_id = ? AND (status = ? OR status = '') AND claimed_at = 0",
			playerID, globalMailID, model.GlobalClaimUnclaimed).
		Updates(map[string]any{"status": model.GlobalClaimClaiming, "updated_at": now})
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected > 0 {
		return model.GlobalClaimClaiming, nil
	}
	var claim model.GlobalMailClaim
	if err := r.db.WithContext(ctx).
		Where("player_id = ? AND global_mail_id = ?", playerID, globalMailID).
		First(&claim).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if claim.Status == model.GlobalClaimCompleted || claim.ClaimedAt > 0 {
		return model.GlobalClaimCompleted, nil
	}
	return claim.Status, nil
}

// CompleteGlobalClaim 标记全服邮件领取完成并记录领取时间。
func (r *Repository) CompleteGlobalClaim(ctx context.Context, playerID, globalMailID int64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.GlobalMailClaim{}).
		Where("player_id = ? AND global_mail_id = ?", playerID, globalMailID).
		Updates(map[string]any{
			"status":     model.GlobalClaimCompleted,
			"claimed_at": now.Unix(),
			"updated_at": now,
		}).Error
}

// ExpiredGlobalMailIDs 分页查询已过期的全服邮件 ID（expire_at 非 0 且不晚于 cutoff）。
//
// 清理任务需要先拿到全局表里的过期邮件 ID，再回玩家分片库删除领取状态，
// 因此以 id > afterID 游标翻页，避免删除 claim 后重复扫描同一批 ID。
// 返回按 id 升序、最多 limit 条；调用方以 len(ids) < limit 判断是否扫完。
func (r *Repository) ExpiredGlobalMailIDs(ctx context.Context, cutoff, afterID int64, limit int) ([]int64, error) {
	var ids []int64
	err := r.global.WithContext(ctx).
		Model(&model.GlobalMail{}).
		Where("expire_at > 0 AND expire_at <= ? AND id > ?", cutoff, afterID).
		Order("id ASC").
		Limit(limit).
		Pluck("id", &ids).Error
	return ids, err
}

// DeleteGlobalClaimsByMailIDs 删除指定全服邮件对应的领取/已读状态，返回删除行数。
//
// 按 global_mail_id 分批删除而非一次 IN 全量，控制单条 SQL 参数个数；
// Vitess 下本表按 player_id 分片，缺少 player_id 条件会广播到全部分片，
// 但该清理只在低频后台任务中运行且每批有上限，可接受广播成本。
func (r *Repository) DeleteGlobalClaimsByMailIDs(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	const chunkSize = 500
	var deleted int64
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		res := r.db.WithContext(ctx).
			Where("global_mail_id IN ?", ids[start:end]).
			Delete(&model.GlobalMailClaim{})
		if res.Error != nil {
			return deleted, res.Error
		}
		deleted += res.RowsAffected
	}
	return deleted, nil
}

// ListActiveAnnouncements 查询当前时间窗内生效的全部公告。
func (r *Repository) ListActiveAnnouncements(ctx context.Context, now int64) ([]model.Announcement, error) {
	var rows []model.Announcement
	err := r.global.WithContext(ctx).
		Where("status = ? AND (start_at = 0 OR start_at <= ?) AND (end_at = 0 OR end_at > ?)",
			model.AnnouncementActive, now, now).
		Order("pinned DESC, sort_order ASC, start_at DESC, id DESC").
		Find(&rows).Error
	return rows, err
}

// CreateAnnouncement 写入公告（global keyspace）。
func (r *Repository) CreateAnnouncement(ctx context.Context, a *model.Announcement) error {
	return r.global.WithContext(ctx).Create(a).Error
}
