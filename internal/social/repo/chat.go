package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/social/model"
	"ngame/pkg/mysql"
)

// Chat 消息与举报状态常量。
const (
	ChatStatusVisible = "visible"
	ChatStatusDeleted = "deleted"
	ChatReportOpen    = "open"
	ChatReportDeleted = "deleted"
	ChatReportDismiss = "dismissed"
)

// CreateChatMessage 写入聊天消息；主键或业务冲突时返回错误。
func (r *Repository) CreateChatMessage(ctx context.Context, msg *model.ChatMessage) error {
	return r.db.WithContext(ctx).Create(msg).Error
}

// GetChatMessage 按 ID 查询聊天消息；不存在返回 (nil, nil)。
func (r *Repository) GetChatMessage(ctx context.Context, id int64) (*model.ChatMessage, error) {
	var row model.ChatMessage
	err := r.db.WithContext(ctx).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListChatMessagesSince 查询 since_id 之后的消息（升序），用于短轮询增量拉取。
func (r *Repository) ListChatMessagesSince(ctx context.Context, channel string, guildID, sinceID int64, limit int) ([]model.ChatMessage, error) {
	q := r.db.WithContext(ctx).Where("channel = ? AND status = ? AND id > ?", channel, ChatStatusVisible, sinceID)
	if channel == "guild" {
		q = q.Where("guild_id = ?", guildID)
	}
	var rows []model.ChatMessage
	err := q.Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListRecentChatMessages 查询频道最近 limit 条消息（按 ID 倒序返回，调用方自行反转）。
func (r *Repository) ListRecentChatMessages(ctx context.Context, channel string, guildID int64, limit int) ([]model.ChatMessage, error) {
	q := r.db.WithContext(ctx).Where("channel = ? AND status = ?", channel, ChatStatusVisible)
	if channel == "guild" {
		q = q.Where("guild_id = ?", guildID)
	}
	var rows []model.ChatMessage
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// MarkChatMessageDeleted 专用更新列，避免误改 created_at（created_at 是消息排序依据）。
func (r *Repository) MarkChatMessageDeleted(ctx context.Context, id, operatorID int64, reason string) (*model.ChatMessage, error) {
	res := r.db.WithContext(ctx).Model(&model.ChatMessage{}).
		Where("id = ? AND status <> ?", id, ChatStatusDeleted).
		Updates(map[string]any{
			"status": ChatStatusDeleted, "deleted_by": operatorID, "delete_reason": reason,
		})
	if res.Error != nil {
		return nil, res.Error
	}
	return r.GetChatMessage(ctx, id)
}

// CreateChatReport 幂等创建举报：同一举报人对同一消息只记录一次。
func (r *Repository) CreateChatReport(ctx context.Context, row *model.ChatReport) (bool, *model.ChatReport, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected > 0 {
		return true, row, nil
	}
	existing, err := r.GetChatReportByMessageReporter(ctx, row.MessageID, row.ReporterID)
	return false, existing, err
}

// GetChatReportByMessageReporter 查询举报人对消息的举报记录。
func (r *Repository) GetChatReportByMessageReporter(ctx context.Context, messageID, reporterID int64) (*model.ChatReport, error) {
	var row model.ChatReport
	err := mysql.Primary(r.db.WithContext(ctx)).Where("message_id = ? AND reporter_id = ?", messageID, reporterID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetChatReport 按 ID 查询举报记录。
func (r *Repository) GetChatReport(ctx context.Context, id int64) (*model.ChatReport, error) {
	var row model.ChatReport
	err := r.db.WithContext(ctx).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpdateChatReport 更新举报处理结果。
func (r *Repository) UpdateChatReport(ctx context.Context, id int64, status, handler, remark string) (*model.ChatReport, error) {
	if err := r.db.WithContext(ctx).Model(&model.ChatReport{}).Where("id = ?", id).
		Updates(map[string]any{
			"status": status, "handler": handler, "remark": remark, "updated_at": time.Now(),
		}).Error; err != nil {
		return nil, err
	}
	return r.GetChatReport(ctx, id)
}

// ListChatReports 按状态筛选举报（status 为空返回全部），按创建时间倒序。
func (r *Repository) ListChatReports(ctx context.Context, status string, limit int) ([]model.ChatReport, error) {
	q := r.db.WithContext(ctx).Model(&model.ChatReport{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var rows []model.ChatReport
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListAllOpenReports 返回所有未处理举报，用于举报处理时关联批量状态更新（当前仅按条处理）。
func (r *Repository) ListOpenReportsByMessage(ctx context.Context, messageID int64) ([]model.ChatReport, error) {
	var rows []model.ChatReport
	err := r.db.WithContext(ctx).Where("message_id = ? AND status = ?", messageID, ChatReportOpen).Find(&rows).Error
	return rows, err
}

// DeleteChatMessagesBefore 清理保留期之前的历史聊天消息，限制单批条数避免长事务。
func (r *Repository) DeleteChatMessagesBefore(ctx context.Context, before time.Time, limit int) (int64, error) {
	var ids []int64
	if err := r.db.WithContext(ctx).Model(&model.ChatMessage{}).
		Where("created_at < ?", before).Order("id ASC").Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Where("id IN ?", ids).Delete(&model.ChatMessage{})
	return res.RowsAffected, res.Error
}
