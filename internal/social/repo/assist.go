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

// GetAssistUsage 查询玩家某日助战使用次数；不存在返回 (nil, nil)。
func (r *Repository) GetAssistUsage(ctx context.Context, playerID int64, date string) (*model.AssistUsage, error) {
	var row model.AssistUsage
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ? AND assist_date = ?", playerID, date).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// TryConsumeAssistUsage 在事务中读取/创建当日记录并仅当未达上限时自增，返回是否成功。
func (r *Repository) TryConsumeAssistUsage(ctx context.Context, playerID int64, date string, limit int32) (bool, int32, error) {
	if limit <= 0 {
		return false, 0, nil
	}
	var used int32
	var ok bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		row := model.AssistUsage{PlayerID: playerID, AssistDate: date, Used: 1, UpdatedAt: now}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			used, ok = 1, true
			return nil
		}
		upd := tx.Model(&model.AssistUsage{}).
			Where("player_id = ? AND assist_date = ? AND used < ?", playerID, date, limit).
			Updates(map[string]any{"used": gorm.Expr("used + 1"), "updated_at": now})
		if upd.Error != nil {
			return upd.Error
		}
		var cur model.AssistUsage
		if err := tx.Where("player_id = ? AND assist_date = ?", playerID, date).Take(&cur).Error; err != nil {
			return err
		}
		used = cur.Used
		ok = upd.RowsAffected > 0
		return nil
	})
	return ok, used, err
}

// DecrementAssistUsage 在开局失败时回滚已占用的次数（尽力而为，不影响主错误返回）。
func (r *Repository) DecrementAssistUsage(ctx context.Context, playerID int64, date string) error {
	return r.db.WithContext(ctx).Model(&model.AssistUsage{}).
		Where("player_id = ? AND assist_date = ? AND used > 0", playerID, date).
		Updates(map[string]any{"used": gorm.Expr("used - 1"), "updated_at": time.Now()}).Error
}
