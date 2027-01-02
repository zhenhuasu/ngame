// Package repo 提供 arena 服务的数据访问。
//
// 所有竞技场业务表位于 global keyspace，服务启动时通过 mysql.global_dsn 建立连接；
// 本地单库未配置 global_dsn 时复用主连接。积分/次数/发奖正确性依赖 DB 唯一键与
// 事务，Redis 仅作为排行与本日次数的读加速。
package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/arena/model"
	"ngame/pkg/mysql"
)

// Repository 封装竞技场业务表的读写。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// DB 暴露底层连接，供服务层需要多表原子更新时显式开启事务。
func (r *Repository) DB() *gorm.DB {
	return r.db
}

// AutoMigrate 自动迁移全部竞技场业务表。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.Season{},
		&model.Defense{},
		&model.Challenge{},
		&model.DailyCounter{},
		&model.PlayerRating{},
		&model.RatingLog{},
		&model.SeasonReward{},
		&model.SeasonSnapshot{},
	)
}

// ===== 赛季 =====

// CreateSeason 创建赛季配置。
func (r *Repository) CreateSeason(ctx context.Context, season *model.Season) error {
	return r.db.WithContext(ctx).Create(season).Error
}

// GetSeason 按 ID 查询赛季，不存在返回 (nil, nil)。
func (r *Repository) GetSeason(ctx context.Context, seasonID int64) (*model.Season, error) {
	var s model.Season
	err := mysql.Primary(r.db.WithContext(ctx)).Where("season_id = ?", seasonID).First(&s).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ListSeasons 查询赛季列表；activeOnly 只返回 active 状态（按创建时间倒序）。
func (r *Repository) ListSeasons(ctx context.Context, activeOnly bool) ([]model.Season, error) {
	q := r.db.WithContext(ctx).Model(&model.Season{})
	if activeOnly {
		q = q.Where("status = ?", model.SeasonStatusActive)
	}
	var list []model.Season
	err := q.Order("season_id DESC").Find(&list).Error
	return list, err
}

// ListDueSeasons 查询已到结束时间且仍为 active 的赛季，供后台结算任务扫描。
func (r *Repository) ListDueSeasons(ctx context.Context, now int64) ([]model.Season, error) {
	var list []model.Season
	err := r.db.WithContext(ctx).Model(&model.Season{}).
		Where("status = ? AND end_at > 0 AND end_at <= ?", model.SeasonStatusActive, now).
		Order("season_id ASC").Find(&list).Error
	return list, err
}

// UpdateSeasonStatus 更新赛季状态，禁止修改已结算赛季。
func (r *Repository) UpdateSeasonStatus(ctx context.Context, seasonID int64, status string, now time.Time) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.Season{}).
		Where("season_id = ? AND status <> ?", seasonID, model.SeasonStatusSettled).
		Updates(map[string]any{"status": status, "updated_at": now})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkSeasonSettled 将赛季标记为已结算（幂等）。
func (r *Repository) MarkSeasonSettled(ctx context.Context, seasonID int64, settledAt int64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.Season{}).
		Where("season_id = ?", seasonID).
		Updates(map[string]any{
			"status":     model.SeasonStatusSettled,
			"settled_at": settledAt,
			"updated_at": now,
		}).Error
}

// ===== 防守阵容 =====

// SaveDefense 事务内创建新的防守版本并切换为当前版本。
//
// 旧版本保留不删除，供在途挑战与历史战报引用；版本号通过 MAX(version)+1 递增，
// 多副本并发由服务层分布式锁 + (player,season,version) 唯一键共同兜底。
func (r *Repository) SaveDefense(ctx context.Context, d *model.Defense) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var maxVer int32
		if err := tx.Model(&model.Defense{}).
			Where("player_id = ? AND season_id = ?", d.PlayerID, d.SeasonID).
			Select("COALESCE(MAX(version), 0)").Scan(&maxVer).Error; err != nil {
			return err
		}
		d.Version = maxVer + 1
		if err := tx.Model(&model.Defense{}).
			Where("player_id = ? AND season_id = ?", d.PlayerID, d.SeasonID).
			Update("is_current", false).Error; err != nil {
			return err
		}
		d.IsCurrent = true
		return tx.Create(d).Error
	})
}

// GetCurrentDefense 返回玩家当前赛季生效的防守快照，无则返回 (nil, nil)。
func (r *Repository) GetCurrentDefense(ctx context.Context, seasonID, playerID int64) (*model.Defense, error) {
	var d model.Defense
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND season_id = ? AND is_current = ?", playerID, seasonID, true).
		Order("version DESC").First(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// GetDefenseVersion 返回指定版本的防守快照，无则返回 (nil, nil)。
func (r *Repository) GetDefenseVersion(ctx context.Context, seasonID, playerID int64, version int32) (*model.Defense, error) {
	var d model.Defense
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND season_id = ? AND version = ?", playerID, seasonID, version).
		First(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// ===== 每日次数 =====

// IncrementDailyCounter 原子扣减一次每日挑战次数；used >= limit 时拒绝。
func (r *Repository) IncrementDailyCounter(ctx context.Context, seasonID, playerID int64, day string, limit int32, now time.Time) (used int32, allowed bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row model.DailyCounter
		qerr := tx.Where("season_id = ? AND player_id = ? AND counter_day = ?", seasonID, playerID, day).
			First(&row).Error
		if errors.Is(qerr, gorm.ErrRecordNotFound) {
			if limit <= 0 {
				return nil
			}
			row = model.DailyCounter{SeasonID: seasonID, PlayerID: playerID, Day: day, Used: 1, UpdatedAt: now}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			used, allowed = 1, true
			return nil
		}
		if qerr != nil {
			return qerr
		}
		if row.Used >= limit {
			used = row.Used
			return nil
		}
		res := tx.Model(&model.DailyCounter{}).
			Where("id = ? AND used < ?", row.ID, limit).
			Updates(map[string]any{"used": gorm.Expr("used + 1"), "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 1 {
			used, allowed = row.Used+1, true
			return nil
		}
		// 并发下已被其他请求占满，重新读取当前值即可。
		var latest model.DailyCounter
		if err := tx.Where("id = ?", row.ID).First(&latest).Error; err != nil {
			return err
		}
		used = latest.Used
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return used, allowed, nil
}

// DecrementDailyCounter 在战斗开局失败时归还一次次数（不低于 0）。
func (r *Repository) DecrementDailyCounter(ctx context.Context, seasonID, playerID int64, day string, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.DailyCounter{}).
		Where("season_id = ? AND player_id = ? AND counter_day = ? AND used > 0", seasonID, playerID, day).
		Updates(map[string]any{"used": gorm.Expr("used - 1"), "updated_at": now}).Error
}

// GetDailyCounter 查询玩家当日已用次数，无记录返回 0。
func (r *Repository) GetDailyCounter(ctx context.Context, seasonID, playerID int64, day string) (int32, error) {
	var row model.DailyCounter
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("season_id = ? AND player_id = ? AND counter_day = ?", seasonID, playerID, day).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return row.Used, nil
}

// ===== 挑战与积分 =====

// CreateChallenge 写入待结算挑战。
func (r *Repository) CreateChallenge(ctx context.Context, ch *model.Challenge) error {
	return r.db.WithContext(ctx).Create(ch).Error
}

// GetChallenge 查询挑战，不存在返回 (nil, nil)。
func (r *Repository) GetChallenge(ctx context.Context, challengeID int64) (*model.Challenge, error) {
	var ch model.Challenge
	err := mysql.Primary(r.db.WithContext(ctx)).Where("challenge_id = ?", challengeID).First(&ch).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

// UpdateChallengeBattleID 回填 battle_id。
func (r *Repository) UpdateChallengeBattleID(ctx context.Context, challengeID int64, battleID string) error {
	return r.db.WithContext(ctx).Model(&model.Challenge{}).
		Where("challenge_id = ?", challengeID).Update("battle_id", battleID).Error
}

// UpdateChallengeStatus 更新待结算挑战状态（failed/expired），仅 pending 可变更。
func (r *Repository) UpdateChallengeStatus(ctx context.Context, challengeID int64, status, summary string, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.Challenge{}).
		Where("challenge_id = ? AND status = ?", challengeID, model.ChallengeStatusPending).
		Updates(map[string]any{"status": status, "summary": summary, "settled_at": now.Unix()}).Error
}

// ExpirePendingChallenges 赛季结算时把未完成挑战标记为过期。
func (r *Repository) ExpirePendingChallenges(ctx context.Context, seasonID int64, now time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.Challenge{}).
		Where("season_id = ? AND status = ?", seasonID, model.ChallengeStatusPending).
		Updates(map[string]any{"status": model.ChallengeStatusExpired, "summary": "season settled", "settled_at": now.Unix()})
	return res.RowsAffected, res.Error
}

// ListChallengesByPlayer 查询玩家作为进攻方/防守方的战报，按创建时间倒序。
func (r *Repository) ListChallengesByPlayer(ctx context.Context, playerID, seasonID int64, role string, limit int) ([]model.Challenge, error) {
	q := r.db.WithContext(ctx).Model(&model.Challenge{})
	if seasonID > 0 {
		q = q.Where("season_id = ?", seasonID)
	}
	switch role {
	case "attacker":
		q = q.Where("attacker_id = ?", playerID)
	case "defender":
		q = q.Where("defender_id = ?", playerID)
	default:
		q = q.Where("(attacker_id = ? OR defender_id = ?)", playerID, playerID)
	}
	var list []model.Challenge
	err := q.Where("status IN ?", []string{model.ChallengeStatusSettled, model.ChallengeStatusFailed, model.ChallengeStatusExpired}).
		Order("created_at DESC").Limit(limit).Find(&list).Error
	return list, err
}

// GetRating 查询玩家赛季积分，无记录返回 nil。
func (r *Repository) GetRating(ctx context.Context, seasonID, playerID int64) (*model.PlayerRating, error) {
	var row model.PlayerRating
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// EnsureRating 幂等确保玩家赛季积分记录存在（默认初始积分），并返回当前记录。
func (r *Repository) EnsureRating(ctx context.Context, seasonID, playerID int64, initialRating int32, now time.Time) (*model.PlayerRating, error) {
	row := model.PlayerRating{SeasonID: seasonID, PlayerID: playerID, Rating: initialRating, UpdatedAt: now}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return nil, err
	}
	return r.GetRating(ctx, seasonID, playerID)
}

// ListRatings 按积分倒序返回赛季排行榜（同分按 player_id 升序稳定排序）。
func (r *Repository) ListRatings(ctx context.Context, seasonID int64, limit int) ([]model.PlayerRating, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var list []model.PlayerRating
	err := r.db.WithContext(ctx).Where("season_id = ?", seasonID).
		Order("rating DESC, player_id ASC").Limit(limit).Find(&list).Error
	return list, err
}

// CountHigherRating 返回积分严格高于给定值（同分按 player_id 更小视为在前）的玩家数。
//
// 拆成两个纯范围条件分别计数：两者都能命中 (season_id, rating, player_id) 复合索引，
// 避免 OR 条件在部分 MySQL 版本退化为扫描整个赛季分区。
func (r *Repository) CountHigherRating(ctx context.Context, seasonID, playerID int64, rating int32) (int64, error) {
	var higher int64
	if err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.PlayerRating{}).
		Where("season_id = ? AND rating > ?", seasonID, rating).
		Count(&higher).Error; err != nil {
		return 0, err
	}
	var sameRatingBefore int64
	if err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.PlayerRating{}).
		Where("season_id = ? AND rating = ? AND player_id < ?", seasonID, rating, playerID).
		Count(&sameRatingBefore).Error; err != nil {
		return 0, err
	}
	return higher + sameRatingBefore, nil
}

// SumDefenseWinToday 统计防守方当日防守成功获得的积分总量，用于每日防守收益上限。
func (r *Repository) SumDefenseWinToday(ctx context.Context, seasonID, playerID int64, dayStart, dayEnd time.Time) (int32, error) {
	var total int32
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.RatingLog{}).
		Where("season_id = ? AND player_id = ? AND reason = ? AND created_at >= ? AND created_at < ?",
			seasonID, playerID, "defense_win", dayStart, dayEnd).
		Select("COALESCE(SUM(delta), 0)").Scan(&total).Error
	return total, err
}

// SettleChallenge 事务内完成挑战状态流转、积分日志幂等插入与玩家积分/胜负统计更新。
//
// 返回 already=true 表示挑战已被其他实例/重复事件结算，调用方直接幂等返回。
func (r *Repository) SettleChallenge(
	ctx context.Context,
	ch *model.Challenge,
	attackerDelta, defenderDelta int32,
	attackerWon bool,
	attackerLogReason, defenderLogReason string,
	now time.Time,
) (already bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.Challenge{}).
			Where("challenge_id = ? AND status = ?", ch.ChallengeID, model.ChallengeStatusPending).
			Updates(map[string]any{
				"status":                model.ChallengeStatusSettled,
				"attacker_won":          attackerWon,
				"destroyed_towers":      ch.DestroyedTowers,
				"defense_base_hp":       ch.DefenseBaseHP,
				"attacker_rating_delta": attackerDelta,
				"defender_rating_delta": defenderDelta,
				"summary":               ch.Summary,
				"settled_at":            now.Unix(),
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			already = true
			return nil
		}
		if err := insertRatingLog(tx, ch.ChallengeID, ch.AttackerID, ch.SeasonID, attackerDelta, attackerLogReason, now); err != nil {
			return err
		}
		if err := applyRatingTx(tx, ch.SeasonID, ch.AttackerID, attackerDelta, attackerWon, !attackerWon, false, false, now); err != nil {
			return err
		}
		if ch.DefenderID > 0 && ch.DefenderID != ch.AttackerID {
			if err := insertRatingLog(tx, ch.ChallengeID, ch.DefenderID, ch.SeasonID, defenderDelta, defenderLogReason, now); err != nil {
				return err
			}
			if err := applyRatingTx(tx, ch.SeasonID, ch.DefenderID, defenderDelta, false, false, !attackerWon, attackerWon, now); err != nil {
				return err
			}
		}
		return nil
	})
	return already, err
}

// insertRatingLog 写入积分流水；唯一键 (challenge_id, player_id) 防止重复加分。
func insertRatingLog(tx *gorm.DB, challengeID, playerID, seasonID int64, delta int32, reason string, now time.Time) error {
	logRow := model.RatingLog{
		ChallengeID: challengeID, PlayerID: playerID, SeasonID: seasonID,
		Delta: delta, Reason: reason, CreatedAt: now,
	}
	return tx.Create(&logRow).Error
}

// applyRatingTx 在事务内更新玩家积分与胜负统计，积分保底 0。
func applyRatingTx(tx *gorm.DB, seasonID, playerID int64, delta int32, win, loss, defenseWin, defenseLoss bool, now time.Time) error {
	var row model.PlayerRating
	err := tx.Where("season_id = ? AND player_id = ?", seasonID, playerID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		row = model.PlayerRating{SeasonID: seasonID, PlayerID: playerID, UpdatedAt: now}
	} else if err != nil {
		return err
	}
	next := row.Rating + delta
	if next < 0 {
		next = 0
	}
	row.Rating = next
	if win {
		row.Wins++
	}
	if loss {
		row.Losses++
	}
	if defenseWin {
		row.DefenseWins++
	}
	if defenseLoss {
		row.DefenseLosses++
	}
	row.UpdatedAt = now
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "player_id"}, {Name: "season_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"rating", "wins", "losses", "defense_wins", "defense_losses", "updated_at"}),
	}).Create(&row).Error
}

// ===== 赛季结算 =====

// InsertSnapshots 批量写入榜单快照；唯一键冲突时跳过以保证重试幂等。
func (r *Repository) InsertSnapshots(ctx context.Context, rows []model.SeasonSnapshot) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows)
	if res.Error != nil {
		return 0, fmt.Errorf("insert arena snapshots: %w", res.Error)
	}
	return int(res.RowsAffected), nil
}

// GetSeasonReward 查询赛季奖励记录，无则返回 nil。
func (r *Repository) GetSeasonReward(ctx context.Context, seasonID, playerID int64) (*model.SeasonReward, error) {
	var row model.SeasonReward
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateSeasonRewardIfAbsent 幂等创建奖励占位，返回是否新建。
func (r *Repository) CreateSeasonRewardIfAbsent(ctx context.Context, row *model.SeasonReward) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// CompleteSeasonReward 标记奖励已完成发放。
func (r *Repository) CompleteSeasonReward(ctx context.Context, seasonID, playerID int64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.SeasonReward{}).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).
		Updates(map[string]any{"status": model.RewardStatusCompleted, "last_error": "", "updated_at": now}).Error
}

// FailSeasonReward 记录发奖失败与重试次数，保持 pending/failed 供后台重试。
func (r *Repository) FailSeasonReward(ctx context.Context, seasonID, playerID int64, errMsg string, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.SeasonReward{}).
		Where("season_id = ? AND player_id = ?", seasonID, playerID).
		Updates(map[string]any{
			"status":      model.RewardStatusPending,
			"last_error":  truncate(errMsg, 250),
			"retry_count": gorm.Expr("retry_count + 1"),
			"updated_at":  now,
		}).Error
}

// ListPendingSeasonRewards 查询尚未完成发放的赛季奖励记录，供后台重试补齐。
func (r *Repository) ListPendingSeasonRewards(ctx context.Context, seasonID int64, limit int) ([]model.SeasonReward, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []model.SeasonReward
	q := r.db.WithContext(ctx).Where("status <> ?", model.RewardStatusCompleted)
	if seasonID > 0 {
		q = q.Where("season_id = ?", seasonID)
	}
	err := q.Order("season_id ASC, id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// truncate 截断错误信息，避免超过 last_error 列长度导致更新失败。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
