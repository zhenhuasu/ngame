// Package repo 提供 admin 服务的跨库只读查询与审计日志写入。
package repo

import (
	"context"
	"time"

	"gorm.io/gorm"

	"ngame/internal/admin/model"
)

// Repository 持有玩家分片库与 global 库连接。
//
// 总览查询只读跨库数据；审计日志只写 global.admin_audit_log，不提供更新/删除方法，
// 保证审计记录追加只写。
type Repository struct {
	primary *gorm.DB
	global  *gorm.DB
}

// New 创建 Repository；global 为空时回退复用 primary（本地单库部署）。
func New(primary, global *gorm.DB) *Repository {
	if global == nil {
		global = primary
	}
	return &Repository{primary: primary, global: global}
}

// AutoMigrate 迁移 admin 自有表结构；仅迁移 global 库的审计表，不触碰其他服务业务表。
func (r *Repository) AutoMigrate() error {
	return r.global.AutoMigrate(
		&model.AuditLog{},
		&model.AdminUser{}, &model.AdminRole{}, &model.AdminUserRole{},
		&model.AdminRolePermission{}, &model.AdminSession{}, &model.Approval{},
	)
}

// GetAccount 按玩家 ID 查询账号摘要；不存在返回 (nil, nil)。
func (r *Repository) GetAccount(ctx context.Context, playerID int64) (*model.AccountRead, error) {
	var acc model.AccountRead
	err := r.global.WithContext(ctx).
		Select("id", "status", "session_version", "mute_until").
		Where("id = ?", playerID).
		Take(&acc).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

// AuditFilter 是审计日志查询条件。
type AuditFilter struct {
	Action     string
	TargetType string
	TargetID   int64
	BeforeID   int64
	// From/To 为 Unix 秒时间范围，0 表示不限制。
	From  int64
	To    int64
	Limit int
}

// InsertAudit 追加一条审计日志。
func (r *Repository) InsertAudit(ctx context.Context, log *model.AuditLog) error {
	return r.global.WithContext(ctx).Create(log).Error
}

// ListAudit 按主键倒序查询审计日志，调用方已做 limit 规范化。
func (r *Repository) ListAudit(ctx context.Context, f AuditFilter) ([]model.AuditLog, error) {
	q := r.global.WithContext(ctx).Model(&model.AuditLog{})
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if f.TargetType != "" {
		q = q.Where("target_type = ?", f.TargetType)
	}
	if f.TargetID > 0 {
		q = q.Where("target_id = ?", f.TargetID)
	}
	if f.BeforeID > 0 {
		q = q.Where("id < ?", f.BeforeID)
	}
	if f.From > 0 {
		q = q.Where("created_at >= ?", time.Unix(f.From, 0))
	}
	if f.To > 0 {
		q = q.Where("created_at <= ?", time.Unix(f.To, 0))
	}
	var rows []model.AuditLog
	if err := q.Order("id DESC").Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
