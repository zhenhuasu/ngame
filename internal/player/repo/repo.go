// Package repo 提供 player 服务的数据访问。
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

// Repository 封装玩家与进度的数据操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.Player{}, &model.StageProgress{}, &model.RewardLedger{}, &model.StageRewardClaim{},
		&model.PlayerSignin{}, &model.PlayerQuestProgress{}, &model.PlayerGuide{}, &model.PlayerEventLedger{},
	)
}

// GetPlayer 查询玩家资料。未找到返回 (nil, nil)。
func (r *Repository) GetPlayer(ctx context.Context, id int64) (*model.Player, error) {
	var p model.Player
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// CreatePlayer 创建玩家资料。
func (r *Repository) CreatePlayer(ctx context.Context, p *model.Player) error {
	return r.db.WithContext(ctx).Create(p).Error
}

// UpdateProfile 更新玩家资料字段（昵称、头像及昵称修改时间）。
// 调用方只传入白名单字段，避免客户端可控字段直接进入更新集合。
func (r *Repository) UpdateProfile(ctx context.Context, id int64, updates map[string]any) error {
	if len(updates) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.Player{}).Where("id = ?", id).Updates(updates).Error
}

// AddReward 原子增加金币、钻石与经验。使用 SQL 表达式避免读改写竞态。
func (r *Repository) AddReward(ctx context.Context, id, gold, diamond, exp int64) error {
	return r.db.WithContext(ctx).Model(&model.Player{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"gold":    gorm.Expr("gold + ?", gold),
			"diamond": gorm.Expr("diamond + ?", diamond),
			"exp":     gorm.Expr("exp + ?", exp),
		}).Error
}

// AddRewardIdempotent 发放奖励，并在 bizID 非空时通过 reward_ledger 唯一键保证幂等。
//
// 返回 duplicate=true 表示该 bizID 已发放过，本次未重复加奖。
// 流水与玩家余额在同一事务提交，避免出现「记了流水但没发奖」或反之。
func (r *Repository) AddRewardIdempotent(ctx context.Context, id, gold, diamond, exp int64, bizID string) (bool, error) {
	if bizID == "" {
		return false, r.AddReward(ctx, id, gold, diamond, exp)
	}
	duplicate := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ledger := &model.RewardLedger{
			PlayerID:  id,
			BizID:     bizID,
			Gold:      gold,
			Diamond:   diamond,
			Exp:       exp,
			CreatedAt: time.Now(),
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(ledger)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			duplicate = true
			return nil
		}
		return tx.Model(&model.Player{}).
			Where("id = ?", id).
			Updates(map[string]any{
				"gold":    gorm.Expr("gold + ?", gold),
				"diamond": gorm.Expr("diamond + ?", diamond),
				"exp":     gorm.Expr("exp + ?", exp),
			}).Error
	})
	return duplicate, err
}

// GetProgress 查询某个玩家在某个关卡的进度。未找到返回 (nil, nil)。
func (r *Repository) GetProgress(ctx context.Context, playerID int64, stageID int32) (*model.StageProgress, error) {
	var p model.StageProgress
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("player_id = ? AND stage_id = ?", playerID, stageID).
		First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// CreateProgress 创建关卡进度。
func (r *Repository) CreateProgress(ctx context.Context, p *model.StageProgress) error {
	return r.db.WithContext(ctx).Create(p).Error
}

// UpdateProgress 更新关卡进度。
func (r *Repository) UpdateProgress(ctx context.Context, p *model.StageProgress) error {
	return r.db.WithContext(ctx).Save(p).Error
}

// ListProgress 返回玩家全部关卡进度。
func (r *Repository) ListProgress(ctx context.Context, playerID int64) ([]model.StageProgress, error) {
	var rows []model.StageProgress
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ?", playerID).
		Order("stage_id ASC").Find(&rows).Error
	return rows, err
}

// ListRewardClaims 返回玩家全部关卡奖励领取记录。
func (r *Repository) ListRewardClaims(ctx context.Context, playerID int64) ([]model.StageRewardClaim, error) {
	var rows []model.StageRewardClaim
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ?", playerID).
		Order("stage_id ASC, claim_type ASC").Find(&rows).Error
	return rows, err
}

// InsertRewardClaim 写入奖励领取记录，返回 duplicate=true 表示已领取过。
func (r *Repository) InsertRewardClaim(ctx context.Context, playerID int64, stageID int32, claimType, bizID string) (bool, error) {
	row := &model.StageRewardClaim{
		PlayerID:  playerID,
		StageID:   stageID,
		ClaimType: claimType,
		BizID:     bizID,
		CreatedAt: time.Now(),
	}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 0, nil
}
