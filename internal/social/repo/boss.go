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

// Boss 状态常量。
const (
	BossStatusActive   = "active"
	BossStatusSettling = "settling"
	BossStatusSettled  = "settled"
	BossStatusDisabled = "disabled"

	BossRewardPending   = "pending"
	BossRewardCompleted = "completed"
	BossRewardFailed    = "failed"
)

// CreateBoss 创建 Boss 实例（boss_id 由服务端生成）。
func (r *Repository) CreateBoss(ctx context.Context, row *model.BossInstance) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// GetBoss 按 ID 查询 Boss；不存在返回 (nil, nil)。
func (r *Repository) GetBoss(ctx context.Context, bossID string) (*model.BossInstance, error) {
	var row model.BossInstance
	err := mysql.Primary(r.db.WithContext(ctx)).Where("boss_id = ?", bossID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListVisibleBosses 列出玩家可见的 Boss：世界 Boss 与玩家所在公会 Boss。
//
// guildID=0 时仅返回世界 Boss，避免未入会玩家看到任意公会 Boss。
func (r *Repository) ListVisibleBosses(ctx context.Context, guildID int64, status string, limit int) ([]model.BossInstance, error) {
	q := r.db.WithContext(ctx).Model(&model.BossInstance{})
	if guildID > 0 {
		q = q.Where("(scope = ? OR (scope = ? AND guild_id = ?))", "world", "guild", guildID)
	} else {
		q = q.Where("scope = ?", "world")
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var rows []model.BossInstance
	err := q.Order("created_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListBossesByStatus 管理端按状态列出 Boss。
func (r *Repository) ListBossesByStatus(ctx context.Context, status string, limit int) ([]model.BossInstance, error) {
	q := r.db.WithContext(ctx).Model(&model.BossInstance{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var rows []model.BossInstance
	err := q.Order("created_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListBossSettleCandidates 返回需要结算的活跃 Boss：HP 归零或已到结束时间。
func (r *Repository) ListBossSettleCandidates(ctx context.Context, now int64, limit int) ([]model.BossInstance, error) {
	var rows []model.BossInstance
	err := r.db.WithContext(ctx).
		Where("status = ? AND (hp <= 0 OR (end_at > 0 AND end_at <= ?))", BossStatusActive, now).
		Order("updated_at ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ApplyBossDamage 原子幂等累计 Boss 伤害并扣减 HP。
//
// 先以 battle_id 唯一键插入伤害记录：命中重复时直接返回 created=false，
// 不重复扣减 HP；插入成功后在同一事务内扣减 HP 并返回扣减后的值。
// 已结算 Boss 不再接受伤害，返回 created=false 且保持原 HP。
func (r *Repository) ApplyBossDamage(ctx context.Context, dmg *model.BossDamage) (created bool, hp int64, status string, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var boss model.BossInstance
		if e := tx.Where("boss_id = ?", dmg.BossID).Take(&boss).Error; e != nil {
			if errors.Is(e, gorm.ErrRecordNotFound) {
				return errBossNotFound
			}
			return e
		}
		hp, status = boss.HP, boss.Status
		if boss.Status != BossStatusActive {
			return nil
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(dmg)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		created = true
		next := boss.HP - dmg.Damage
		if next < 0 {
			next = 0
		}
		if err := tx.Model(&model.BossInstance{}).Where("boss_id = ?", boss.BossID).
			Updates(map[string]any{"hp": next, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		hp = next
		return nil
	})
	if errors.Is(err, errBossNotFound) {
		return false, 0, "", nil
	}
	return created, hp, status, err
}

var errBossNotFound = errors.New("boss not found")

// UpdateBossHP 直接更新 HP 快照，用于 Redis 修复或管理端同步。
func (r *Repository) UpdateBossHP(ctx context.Context, bossID string, hp int64) error {
	return r.db.WithContext(ctx).Model(&model.BossInstance{}).Where("boss_id = ?", bossID).
		Updates(map[string]any{"hp": hp, "updated_at": time.Now()}).Error
}

// MarkBossSettling 条件更新为结算中，防止多实例重复结算。
func (r *Repository) MarkBossSettling(ctx context.Context, bossID string, staleBefore time.Time) (bool, error) {
	// 同时允许接管超过 staleBefore 仍停留在 settling 的记录，
	// 防止实例在标记结算后崩溃导致 Boss 永远无法结算。
	res := r.db.WithContext(ctx).Model(&model.BossInstance{}).
		Where("boss_id = ? AND (status = ? OR (status = ? AND updated_at < ?))",
			bossID, BossStatusActive, BossStatusSettling, staleBefore).
		Updates(map[string]any{"status": BossStatusSettling, "updated_at": time.Now()})
	return res.RowsAffected > 0, res.Error
}

// MarkBossSettled 标记 Boss 已结算并记录结算时间。
func (r *Repository) MarkBossSettled(ctx context.Context, bossID string, settledAt int64) error {
	return r.db.WithContext(ctx).Model(&model.BossInstance{}).Where("boss_id = ?", bossID).
		Updates(map[string]any{"status": BossStatusSettled, "settled_at": settledAt, "updated_at": time.Now()}).Error
}

// RevertBossToActive 结算中途失败时恢复到活跃态，让后台任务可重试（奖励已有幂等记录）。
func (r *Repository) RevertBossToActive(ctx context.Context, bossID string) error {
	return r.db.WithContext(ctx).Model(&model.BossInstance{}).
		Where("boss_id = ? AND status = ?", bossID, BossStatusSettling).
		Updates(map[string]any{"status": BossStatusActive, "updated_at": time.Now()}).Error
}

// ListBossDamageByBoss 按伤害记录时间顺序列出，用于累计总伤害与最后一击判定。
func (r *Repository) ListBossDamageByBoss(ctx context.Context, bossID string) ([]model.BossDamage, error) {
	var rows []model.BossDamage
	err := r.db.WithContext(ctx).Where("boss_id = ?", bossID).Order("id ASC").Find(&rows).Error
	return rows, err
}

// ListBossDamageRank 按玩家聚合伤害并倒序（DB 兜底/结算用）。
func (r *Repository) ListBossDamageRank(ctx context.Context, bossID string, limit int) ([]BossRankRow, error) {
	var rows []BossRankRow
	err := r.db.WithContext(ctx).Model(&model.BossDamage{}).
		Select("player_id, SUM(damage) AS damage").
		Where("boss_id = ?", bossID).
		Group("player_id").Order("damage DESC, player_id ASC").Limit(limit).Scan(&rows).Error
	return rows, err
}

// BossRankRow 是 DB 聚合的 Boss 伤害排行行。
type BossRankRow struct {
	PlayerID int64 `gorm:"column:player_id"`
	Damage   int64 `gorm:"column:damage"`
}

// CreateBossChallenge 记录一次 Boss 挑战开局。
func (r *Repository) CreateBossChallenge(ctx context.Context, row *model.BossChallenge) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// CountBossChallengesByDate 统计玩家某日对指定 Boss 的挑战次数。
func (r *Repository) CountBossChallengesByDate(ctx context.Context, bossID string, playerID int64, date string) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.BossChallenge{}).
		Where("boss_id = ? AND player_id = ? AND challenge_date = ?", bossID, playerID, date).Count(&count).Error
	return count, err
}

// GetBossChallenge 按 ID 查询挑战；不存在返回 (nil, nil)。
func (r *Repository) GetBossChallenge(ctx context.Context, id int64) (*model.BossChallenge, error) {
	var row model.BossChallenge
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateBossReward 幂等创建奖励记录；唯一键冲突或者同 (boss,player,type) 已存在时返回已存在记录。
func (r *Repository) CreateBossReward(ctx context.Context, row *model.BossReward) (bool, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// GetBossRewardByBizID 按业务幂等键查询奖励记录。
func (r *Repository) GetBossRewardByBizID(ctx context.Context, bizID string) (*model.BossReward, error) {
	var row model.BossReward
	err := mysql.Primary(r.db.WithContext(ctx)).Where("biz_id = ?", bizID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpdateBossRewardStatus 更新奖励发放状态。
func (r *Repository) UpdateBossRewardStatus(ctx context.Context, bizID, status string) error {
	return r.db.WithContext(ctx).Model(&model.BossReward{}).Where("biz_id = ?", bizID).
		Update("status", status).Error
}

// ListPendingBossRewards 返回待重试的 Boss 奖励记录。
func (r *Repository) ListPendingBossRewards(ctx context.Context, limit int) ([]model.BossReward, error) {
	var rows []model.BossReward
	err := r.db.WithContext(ctx).Where("status IN ?", []string{BossRewardPending, BossRewardFailed}).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
