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
	"ngame/pkg/mysql"
)

// 支持的币种标识。空字符串由 NormalizeCurrency 归一化为金币，保持旧调用兼容。
const (
	CurrencyGold    = "gold"
	CurrencyDiamond = "diamond"
	// CurrencyStamina 是好友互赠体力使用的独立账本币种；独立表避免与金币/钻石争用数据页。
	CurrencyStamina = "stamina"
)

// ErrInsufficient 表示扣减时余额不足。事务会因此回滚，流水不会被记录。
var ErrInsufficient = errors.New("insufficient balance")

// ErrUnsupportedCurrency 表示请求了账本未支持的币种。
var ErrUnsupportedCurrency = errors.New("unsupported currency")

// ErrOriginalNotFound 表示退款校验找不到对应的原始流水，拒绝凭空退款。
var ErrOriginalNotFound = errors.New("original ledger not found")

// ErrRefundAmountMismatch 表示退款金额与原流水绝对值不一致，当前仅允许整单全退。
var ErrRefundAmountMismatch = errors.New("refund amount mismatch")

// Repository 封装多币种账户与账本操作。
type Repository struct {
	db *gorm.DB
}

// New 创建 Repository。
func New(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// AutoMigrate 自动迁移金币与钻石表结构。
func (r *Repository) AutoMigrate() error {
	return r.db.AutoMigrate(
		&model.GoldAccount{}, &model.GoldLedger{},
		&model.DiamondAccount{}, &model.DiamondLedger{},
		&model.StaminaAccount{}, &model.StaminaLedger{},
	)
}

// NormalizeCurrency 将请求币种归一化为稳定标识。
//
// 空字符串兼容历史接口默认金币；未知币种直接报错，避免静默落到错误账本。
func NormalizeCurrency(currency string) (string, error) {
	switch currency {
	case "", CurrencyGold:
		return CurrencyGold, nil
	case CurrencyDiamond:
		return CurrencyDiamond, nil
	case CurrencyStamina:
		return CurrencyStamina, nil
	default:
		return "", ErrUnsupportedCurrency
	}
}

// tables 返回币种对应的账户表与流水表名（仅白名单常量，避免 SQL 注入）。
func tables(currency string) (accountTable, ledgerTable string, err error) {
	c, err := NormalizeCurrency(currency)
	if err != nil {
		return "", "", err
	}
	switch c {
	case CurrencyDiamond:
		return "diamond_account", "diamond_ledger", nil
	case CurrencyStamina:
		return "stamina_account", "stamina_ledger", nil
	default:
		return "gold_account", "gold_ledger", nil
	}
}

// GetBalance 查询玩家指定币种余额，账户不存在时返回 0。
func (r *Repository) GetBalance(ctx context.Context, playerID int64, currency string) (int64, error) {
	accountTable, _, err := tables(currency)
	if err != nil {
		return 0, err
	}
	var acc struct {
		Balance int64 `gorm:"column:balance"`
	}
	err = mysql.Primary(r.db.WithContext(ctx)).Table(accountTable).
		Select("balance").Where("player_id = ?", playerID).Take(&acc).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return acc.Balance, nil
}

// Credit 增加指定币种余额，返回最新余额。
//
// 先插入幂等流水再更新余额：唯一键冲突说明该业务流水已入账，
// 此时直接返回当前余额（duplicate=true），不重复加钱。
// 两步在同一事务内完成，避免「记了流水没加钱」或「加了钱没流水」。
func (r *Repository) Credit(ctx context.Context, playerID, amount int64, bizType, bizID, currency string) (balance int64, duplicate bool, err error) {
	if amount <= 0 {
		return 0, false, fmt.Errorf("credit amount must be positive")
	}
	accountTable, ledgerTable, err := tables(currency)
	if err != nil {
		return 0, false, err
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dup, err := insertLedger(tx, ledgerTable, playerID, bizType, bizID, amount)
		if err != nil {
			return err
		}
		if dup {
			duplicate = true
			return nil
		}

		now := time.Now()
		// 账户不存在时先建零余额账户；并发创建由唯一主键兜底
		if err := tx.Table(accountTable).Clauses(clause.OnConflict{DoNothing: true}).
			Create(newAccount(currency, playerID, now)).Error; err != nil {
			return err
		}
		if err := tx.Table(accountTable).
			Where("player_id = ?", playerID).
			Updates(map[string]any{
				"balance":    gorm.Expr("balance + ?", amount),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}

		// 行锁读取本事务内的最新余额，作为流水的 balance_after 审计值
		var acc struct {
			Balance int64 `gorm:"column:balance"`
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Table(accountTable).Where("player_id = ?", playerID).
			Take(&acc).Error; err != nil {
			return err
		}
		balance = acc.Balance
		return tx.Table(ledgerTable).
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, bizType, bizID).
			Update("balance_after", balance).Error
	})
	if err != nil {
		return 0, false, err
	}
	if duplicate {
		// 事务外读取，确保能看到并发事务已提交的余额
		balance, err = r.GetBalance(ctx, playerID, currency)
	}
	return balance, duplicate, err
}

// Debit 扣减指定币种余额，返回最新余额。
//
// 与 Credit 同样先插入幂等流水；余额不足时返回 ErrInsufficient 并回滚事务，
// 使本次流水不落库，玩家充值后可用同一 biz_id 重试。
func (r *Repository) Debit(ctx context.Context, playerID, amount int64, bizType, bizID, currency string) (balance int64, duplicate bool, err error) {
	if amount <= 0 {
		return 0, false, fmt.Errorf("debit amount must be positive")
	}
	accountTable, ledgerTable, err := tables(currency)
	if err != nil {
		return 0, false, err
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dup, err := insertLedger(tx, ledgerTable, playerID, bizType, bizID, -amount)
		if err != nil {
			return err
		}
		if dup {
			duplicate = true
			return nil
		}

		now := time.Now()
		if err := tx.Table(accountTable).Clauses(clause.OnConflict{DoNothing: true}).
			Create(newAccount(currency, playerID, now)).Error; err != nil {
			return err
		}
		res := tx.Table(accountTable).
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

		var acc struct {
			Balance int64 `gorm:"column:balance"`
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Table(accountTable).Where("player_id = ?", playerID).
			Take(&acc).Error; err != nil {
			return err
		}
		balance = acc.Balance
		return tx.Table(ledgerTable).
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, bizType, bizID).
			Update("balance_after", balance).Error
	})
	if err != nil {
		return 0, false, err
	}
	if duplicate {
		balance, err = r.GetBalance(ctx, playerID, currency)
	}
	return balance, duplicate, err
}

// Refund 依据原始流水执行整单反向记账并写入 biz_type=refund 的退款流水。
//
// 先在事务内读取原流水并校验金额，再插入退款流水：原流水为扣款时正向退回，
// 原流水为入账时反向扣回，扣回余额不足会整体回滚。退款流水唯一键保证同一退款号只执行一次。
func (r *Repository) Refund(ctx context.Context, playerID int64, originalBizType, originalBizID, refundBizID string, amount int64, currency string) (balance int64, duplicate bool, err error) {
	if amount <= 0 {
		return 0, false, fmt.Errorf("refund amount must be positive")
	}
	accountTable, ledgerTable, err := tables(currency)
	if err != nil {
		return 0, false, err
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var original struct {
			Amount int64 `gorm:"column:amount"`
		}
		if err := tx.Table(ledgerTable).
			Select("amount").
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, originalBizType, originalBizID).
			Take(&original).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOriginalNotFound
			}
			return err
		}
		if original.Amount == 0 || amount != absInt64(original.Amount) {
			return ErrRefundAmountMismatch
		}
		// 原流水为负（扣款）时正向退回；原流水为正（入账）时反向扣回，绝不生成同向流水。
		delta := -original.Amount
		now := time.Now()
		ledger := newLedger(ledgerTable, playerID, "refund", refundBizID, delta, now)
		res := tx.Table(ledgerTable).Clauses(clause.OnConflict{DoNothing: true}).Create(ledger)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			duplicate = true
			return nil
		}
		if err := tx.Table(accountTable).Clauses(clause.OnConflict{DoNothing: true}).
			Create(newAccount(currency, playerID, now)).Error; err != nil {
			return err
		}
		switch {
		case delta < 0:
			deduct := -delta
			res := tx.Table(accountTable).
				Where("player_id = ? AND balance >= ?", playerID, deduct).
				Updates(map[string]any{
					"balance":    gorm.Expr("balance - ?", deduct),
					"updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrInsufficient
			}
		default:
			if err := tx.Table(accountTable).
				Where("player_id = ?", playerID).
				Updates(map[string]any{
					"balance":    gorm.Expr("balance + ?", delta),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}
		var acc struct {
			Balance int64 `gorm:"column:balance"`
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Table(accountTable).Where("player_id = ?", playerID).
			Take(&acc).Error; err != nil {
			return err
		}
		balance = acc.Balance
		return tx.Table(ledgerTable).
			Where("player_id = ? AND biz_type = ? AND biz_id = ?", playerID, "refund", refundBizID).
			Update("balance_after", balance).Error
	})
	if err != nil {
		return 0, false, err
	}
	if duplicate {
		// 并发命中同一退款流水时，事务内可能读不到另一事务提交后的余额，提交后重新读取。
		balance, err = r.GetBalance(ctx, playerID, currency)
	}
	return balance, duplicate, err
}

// absInt64 返回 int64 绝对值，用于与原流水金额核对退款额。
func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// insertLedger 写入流水，返回 true 表示唯一键冲突（该业务流水已处理过）。
func insertLedger(tx *gorm.DB, ledgerTable string, playerID int64, bizType, bizID string, amount int64) (bool, error) {
	res := tx.Table(ledgerTable).Clauses(clause.OnConflict{DoNothing: true}).
		Create(newLedger(ledgerTable, playerID, bizType, bizID, amount, time.Now()))
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 0, nil
}

// newAccount 按币种返回对应的账户模型指针。
// 必须传入带 TableName 的模型而不是 map：GORM 对 map 的 OnConflict DoNothing
// 无法推导主键，会生成语法不完整的 SQL。
func newAccount(currency string, playerID int64, now time.Time) any {
	switch currency {
	case CurrencyDiamond:
		return &model.DiamondAccount{PlayerID: playerID, Balance: 0, UpdatedAt: now}
	case CurrencyStamina:
		return &model.StaminaAccount{PlayerID: playerID, Balance: 0, UpdatedAt: now}
	default:
		return &model.GoldAccount{PlayerID: playerID, Balance: 0, UpdatedAt: now}
	}
}

// newLedger 按流水表返回对应的流水模型指针，理由同 newAccount。
func newLedger(ledgerTable string, playerID int64, bizType, bizID string, amount int64, now time.Time) any {
	switch ledgerTable {
	case "diamond_ledger":
		return &model.DiamondLedger{
			PlayerID: playerID, BizType: bizType, BizID: bizID,
			Amount: amount, CreatedAt: now,
		}
	case "stamina_ledger":
		return &model.StaminaLedger{
			PlayerID: playerID, BizType: bizType, BizID: bizID,
			Amount: amount, CreatedAt: now,
		}
	default:
		return &model.GoldLedger{
			PlayerID: playerID, BizType: bizType, BizID: bizID,
			Amount: amount, CreatedAt: now,
		}
	}
}
