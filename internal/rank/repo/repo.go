// Package repo 提供 rank 服务赛季配置、结算发奖与快照表的数据访问。
package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/rank/model"
)

// Repository 封装 rank 服务的全局 MySQL 表操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移赛季配置、结算发奖与快照表。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.Season{},
		&model.SeasonReward{},
		&model.SeasonSnapshot{},
	)
}

// SeedDefault 仅在赛季表为空时写入一个长期默认赛季，供本地骨架与冒烟直接体验赛季榜。
//
// 生产环境不调用该 Seed，避免凭空出现运营未配置的赛季；无赛季配置时 rank
// 会按路线图要求回退写旧 key `rank:stage:{stageID}`。
func (r *Repository) SeedDefault(ctx context.Context) error {
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.Season{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	now := time.Now()
	season := &model.Season{
		SeasonID:        1,
		Name:            "S1 默认赛季",
		StartAt:         0,
		EndAt:           4102444800, // 2100-01-01，避免本地默认赛季自动结束
		StageMin:        0,
		StageMax:        0,
		Modes:           "",
		RewardRulesJSON: `[{"rank_from":1,"rank_to":1,"reward":{"gold":100,"diamond":10}},{"rank_from":2,"rank_to":10,"reward":{"gold":50}}]`,
		TopN:            100,
		Status:          model.SeasonStatusActive,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	return r.db.WithContext(ctx).Create(season).Error
}

// CreateSeason 写入赛季配置；主键冲突由上层转换为业务冲突错误。
func (r *Repository) CreateSeason(ctx context.Context, season *model.Season) error {
	return r.db.WithContext(ctx).Create(season).Error
}

// UpdateSeasonStatus 更新赛季状态（active/disabled），返回是否实际更新。
//
// 条件中排除 settled，避免与结算任务并发时把已结算赛季改回 active/disabled；
// 已结算赛季只能由结算流程写入 settled 状态。
func (r *Repository) UpdateSeasonStatus(ctx context.Context, seasonID int64, status string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Season{}).
		Where("season_id = ? AND status <> ?", seasonID, model.SeasonStatusSettled).
		Updates(map[string]any{
			"status":     status,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetSeason 按 ID 查询赛季；不存在返回 (nil, nil)。
func (r *Repository) GetSeason(ctx context.Context, seasonID int64) (*model.Season, error) {
	var s model.Season
	err := r.db.WithContext(ctx).Where("season_id = ?", seasonID).First(&s).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ListSeasons 按开始时间与赛季 ID 倒序返回赛季配置。
func (r *Repository) ListSeasons(ctx context.Context) ([]model.Season, error) {
	var rows []model.Season
	err := r.db.WithContext(ctx).Order("start_at DESC, season_id DESC").Find(&rows).Error
	return rows, err
}

// ListDueSeasons 查询已到结束时间但仍未结算的活动赛季。
func (r *Repository) ListDueSeasons(ctx context.Context, now int64) ([]model.Season, error) {
	var rows []model.Season
	err := r.db.WithContext(ctx).
		Where("status = ? AND end_at > 0 AND end_at <= ?", model.SeasonStatusActive, now).
		Order("end_at ASC, season_id ASC").
		Find(&rows).Error
	return rows, err
}

// MarkSeasonSettled 将赛季标记为已结算；条件更新保证只推进一次，但仍幂等返回当前状态。
func (r *Repository) MarkSeasonSettled(ctx context.Context, seasonID, settledAt int64) error {
	return r.db.WithContext(ctx).Model(&model.Season{}).
		Where("season_id = ?", seasonID).
		Updates(map[string]any{
			"status":     model.SeasonStatusSettled,
			"settled_at": settledAt,
			"updated_at": time.Now(),
		}).Error
}

// CreateSeasonRewardIfAbsent 幂等插入发奖记录；已存在返回 inserted=false。
func (r *Repository) CreateSeasonRewardIfAbsent(ctx context.Context, row *model.SeasonReward) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetSeasonReward 查询赛季对某玩家的发奖记录；不存在返回 (nil, nil)。
func (r *Repository) GetSeasonReward(ctx context.Context, seasonID, playerID int64) (*model.SeasonReward, error) {
	var row model.SeasonReward
	err := r.db.WithContext(ctx).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CompleteSeasonReward 将发奖记录推进到已完成状态。
func (r *Repository) CompleteSeasonReward(ctx context.Context, seasonID, playerID int64) error {
	return r.db.WithContext(ctx).Model(&model.SeasonReward{}).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).
		Updates(map[string]any{
			"status":     model.RewardStatusCompleted,
			"last_error": "",
			"updated_at": time.Now(),
		}).Error
}

// FailSeasonReward 记录本次发奖失败原因并递增重试次数，供排查和后续重试。
func (r *Repository) FailSeasonReward(ctx context.Context, seasonID, playerID int64, errMsg string) error {
	if len(errMsg) > 240 {
		errMsg = errMsg[:240]
	}
	return r.db.WithContext(ctx).Model(&model.SeasonReward{}).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).
		Updates(map[string]any{
			"last_error":  errMsg,
			"retry_count": gorm.Expr("retry_count + 1"),
			"updated_at":  time.Now(),
		}).Error
}

// InsertSnapshots 幂等写入榜单快照，返回本次实际插入的行数。
func (r *Repository) InsertSnapshots(ctx context.Context, rows []model.SeasonSnapshot) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	const batchSize = 200
	inserted := 0
	for start := 0; start < len(rows); start += batchSize {
		end := start + batchSize
		if end > len(rows) {
			end = len(rows)
		}
		res := r.db.WithContext(ctx).
			Clauses(clause.OnConflict{DoNothing: true}).
			Create(rows[start:end])
		if res.Error != nil {
			return inserted, res.Error
		}
		inserted += int(res.RowsAffected)
	}
	return inserted, nil
}

// ListSnapshots 分页查询指定赛季与榜单维度的历史快照，按名次升序。
func (r *Repository) ListSnapshots(ctx context.Context, seasonID int64, board, boardKey string, page, pageSize int32) ([]model.SeasonSnapshot, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.SeasonSnapshot{}).
		Where("season_id = ? AND board = ? AND board_key = ?", seasonID, board, boardKey)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	offset := int((page - 1) * pageSize)
	var rows []model.SeasonSnapshot
	if err := q.Order("board_rank ASC").Offset(offset).Limit(int(pageSize)).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}
