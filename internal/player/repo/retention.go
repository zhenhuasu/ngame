// Package repo 提供玩家签到、任务进度、引导与事件去重的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/player/model"
	"ngame/pkg/mysql"
)

// ProgressDelta 描述一次事件对某任务/成就周期的进度增量。
type ProgressDelta struct {
	QuestID   int32
	PeriodKey string
	Delta     int32
	Target    int32
}

// GetSignin 查询玩家某天的签到记录。未找到返回 (nil, nil)。
func (r *Repository) GetSignin(ctx context.Context, playerID int64, date string) (*model.PlayerSignin, error) {
	var row model.PlayerSignin
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND sign_date = ?", playerID, date).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListRecentSignins 返回玩家最近若干天的签到日期，用于签到状态展示。
func (r *Repository) ListRecentSignins(ctx context.Context, playerID int64, sinceDate string) ([]model.PlayerSignin, error) {
	var rows []model.PlayerSignin
	err := r.db.WithContext(ctx).
		Where("player_id = ? AND sign_date >= ?", playerID, sinceDate).
		Order("sign_date ASC").Find(&rows).Error
	return rows, err
}

// InsertSignin 写入签到记录；duplicate=true 表示当天已签到过。
func (r *Repository) InsertSignin(ctx context.Context, row *model.PlayerSignin) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 0, nil
}

// ListProgress 返回玩家全部任务/成就进度。
func (r *Repository) ListQuestProgress(ctx context.Context, playerID int64) ([]model.PlayerQuestProgress, error) {
	var rows []model.PlayerQuestProgress
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).
		Order("quest_id ASC, period_key ASC").Find(&rows).Error
	return rows, err
}

// GetProgress 查询某任务在某周期的进度。未找到返回 (nil, nil)。
func (r *Repository) GetQuestProgress(ctx context.Context, playerID int64, questID int32, periodKey string) (*model.PlayerQuestProgress, error) {
	var row model.PlayerQuestProgress
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND quest_id = ? AND period_key = ?", playerID, questID, periodKey).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ApplyEvent 在单个事务中完成事件去重与进度累计。
//
// duplicate=true 表示该 eventID 已处理过；事件去重行与所有进度更新同事务提交，
// 避免出现“事件已记为处理完成但进度未更新”的丢进度窗口。进度用 CASE 表达式
// 在 SQL 内封顶到 target，并发事件不会把进度累加超过目标值。
func (r *Repository) ApplyEvent(ctx context.Context, playerID int64, eventID string, deltas []ProgressDelta) (bool, error) {
	if eventID == "" {
		return false, errors.New("event_id required")
	}
	duplicate := false
	now := time.Now()
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ledger := &model.PlayerEventLedger{PlayerID: playerID, EventID: eventID, CreatedAt: now}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(ledger)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			duplicate = true
			return nil
		}
		for _, d := range deltas {
			if d.Delta <= 0 || d.QuestID <= 0 || d.PeriodKey == "" {
				continue
			}
			target := d.Target
			if target <= 0 {
				target = d.Delta
			}
			row := &model.PlayerQuestProgress{
				PlayerID:  playerID,
				QuestID:   d.QuestID,
				PeriodKey: d.PeriodKey,
				Progress:  d.Delta,
				UpdatedAt: now,
			}
			if row.Progress > target {
				row.Progress = target
			}
			// progress 更新使用 CASE 而非 LEAST，兼容 SQLite 单测与 MySQL 生产。
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "player_id"}, {Name: "quest_id"}, {Name: "period_key"}},
				DoUpdates: clause.Assignments(map[string]any{
					"progress": gorm.Expr(
						"CASE WHEN progress + ? >= ? THEN ? ELSE progress + ? END",
						d.Delta, target, target, d.Delta,
					),
					"updated_at": now,
				}),
			}).Create(row).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
	return duplicate, err
}

// MarkClaimed 标记任务/成就奖励已领取；返回 duplicate=true 表示此前已标记。
func (r *Repository) MarkClaimed(ctx context.Context, playerID int64, questID int32, periodKey string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.PlayerQuestProgress{}).
		Where("player_id = ? AND quest_id = ? AND period_key = ? AND claimed = ?", playerID, questID, periodKey, false).
		Updates(map[string]any{"claimed": true, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return false, nil
	}
	// 条件更新未命中：可能已标记，也可能行不存在（由调用方先保证进度行存在）。
	row, err := r.GetQuestProgress(ctx, playerID, questID, periodKey)
	if err != nil {
		return false, err
	}
	return row != nil && row.Claimed, nil
}

// GetGuide 查询玩家新手引导进度。未找到返回 (nil, nil)，等同于 step=0。
func (r *Repository) GetGuide(ctx context.Context, playerID int64) (*model.PlayerGuide, error) {
	var row model.PlayerGuide
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ?", playerID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpdateGuideStep 仅当当前步骤等于 fromStep 时推进到 toStep。
// 返回 updated=false 表示并发请求已推进或当前步骤不符，由调用方重读判断幂等。
func (r *Repository) UpdateGuideStep(ctx context.Context, playerID int64, fromStep, toStep int32) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.PlayerGuide{}).
		Where("player_id = ? AND step = ?", playerID, fromStep).
		Updates(map[string]any{"step": toStep, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// CreateGuideIfAbsent 在玩家没有引导行时插入初始步骤。
func (r *Repository) CreateGuideIfAbsent(ctx context.Context, playerID int64) error {
	row := &model.PlayerGuide{PlayerID: playerID, Step: 0, UpdatedAt: time.Now()}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error
}
