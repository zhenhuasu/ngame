// Package repo 提供 wallet 服务的数据访问。
package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/wallet/model"
)

// ErrInsufficient 表示扣减时余额不足。事务会因此回滚，流水不会被记录。
var ErrInsufficient = errors.New("insufficient gold balance")

// Repository 封装金币账户与账本操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(&model.GoldAccount{}, &model.GoldLedger{})
}

// GetBalance 查询玩家余额，账户不存在时返回 0。
func (r *Repository) GetBalance(ctx context.Context, playerID int64) (int64, error) {
	var acc model.GoldAccount
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).First(&acc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return acc.Balance, nil
}

// Credit 增加金币，返回最新余额。
//
// 先插入幂等流水再更新余额：唯一键冲突说明该业务流水已入账，
// 此时直接返回当前余额（duplicate=true），不重复加钱。
// 两步在同一事务内完成，避免「记了流水没加钱」或「加了钱没流水」。
func (r *Repository) Credit(ctx context.Context, playerID, amount int64, bizType, bizID string) (balance int64, duplicate bool, err error) {
	if amount <= 0 {
		return 0, false, fmt.Errorf("credit amount must be positive")
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dup, err := insertLedger(tx, playerID, bizType, bizID, amount)
		if err != nil {
			return err
		}
		if dup {
			duplicate = true
			return nil
		}

		now := time.Now()
		// 账户不存在时先建零余额账户；并发创建由唯一主键兜底
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.GoldAccount{PlayerID: playerID, Balance: 0, UpdatedAt: now}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.GoldAccount{}).
			Where("player_id = ?", playerID).
			Updates(map[string]any{
				"balance":    gorm.Expr("balance + ?", amount),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}

		// 行锁读取本事务内的最新余额，作为流水的 balance_after 审计值
		var acc model.GoldAccount
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("player_id = ?", playerID).First(&acc).Error; err != nil {
			return err
		}
		balance = acc.Balance
		return tx.Model(&model.GoldLedger{}).
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, bizType, bizID).
			Update("balance_after", balance).Error
	})
	if err != nil {
		return 0, false, err
	}
	if duplicate {
		// 事务外读取，确保能看到并发事务已提交的余额
		balance, err = r.GetBalance(ctx, playerID)
	}
	return balance, duplicate, err
}

// Debit 扣减金币，返回最新余额。
//
// 与 Credit 同样先插入幂等流水；余额不足时返回 ErrInsufficient 并回滚事务，
// 使本次流水不落库，玩家充值后可用同一 biz_id 重试。
func (r *Repository) Debit(ctx context.Context, playerID, amount int64, bizType, bizID string) (balance int64, duplicate bool, err error) {
	if amount <= 0 {
		return 0, false, fmt.Errorf("debit amount must be positive")
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dup, err := insertLedger(tx, playerID, bizType, bizID, -amount)
		if err != nil {
			return err
		}
		if dup {
			duplicate = true
			return nil
		}

		now := time.Now()
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&model.GoldAccount{PlayerID: playerID, Balance: 0, UpdatedAt: now}).Error; err != nil {
			return err
		}
		res := tx.Model(&model.GoldAccount{}).
			Where("player_id = ? AND balance >= ?", playerID, amount).
			Updates(map[string]any{
				"balance":    gorm.Expr("balance - ?", amount),
				"updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 返回错误让事务回滚，刚插入的扣减流水随之撤销
			return ErrInsufficient
		}

		var acc model.GoldAccount
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("player_id = ?", playerID).First(&acc).Error; err != nil {
			return err
		}
		balance = acc.Balance
		return tx.Model(&model.GoldLedger{}).
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, bizType, bizID).
			Update("balance_after", balance).Error
	})
	if err != nil {
		return 0, false, err
	}
	if duplicate {
		balance, err = r.GetBalance(ctx, playerID)
	}
	return balance, duplicate, err
}

// insertLedger 写入流水，返回 true 表示唯一键冲突（该业务流水已处理过）。
func insertLedger(tx *gorm.DB, playerID int64, bizType, bizID string, amount int64) (bool, error) {
	row := &model.GoldLedger{
		PlayerID:  playerID,
		BizType:   bizType,
		BizID:     bizID,
		Amount:    amount,
		CreatedAt: time.Now(),
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 0, nil
}
