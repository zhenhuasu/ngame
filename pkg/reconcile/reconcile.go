// Package reconcile 提供只读的数据一致性对账任务。
//
// 对账是强一致账本与异步最终一致链路的最后一道防线：定期核对
// gold_account 与最新金币流水、已支付订单与入账流水、已发金币邮件与入账流水，
// 只发现并上报差异，不自动修改数据，避免错误对账逻辑放大资金风险。
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"

	"ngame/pkg/metrics"
)

// 检查项名称同时作为 Prometheus 指标标签，保持稳定且低基数。
const (
	CheckWalletBalance  = "wallet_balance_vs_ledger"
	CheckDiamondBalance = "diamond_balance_vs_ledger"
	CheckStaminaBalance = "stamina_balance_vs_ledger"
	CheckPaymentGold    = "payment_delivered_missing_gold"
	CheckMailGold       = "mail_gold_missing_ledger"
	CheckShopDelivered  = "shop_delivered_missing_charge"
)

// Mismatch 描述一条对账差异样本。
type Mismatch struct {
	Check    string `json:"check"`
	PlayerID int64  `json:"player_id,omitempty"`
	BizID    string `json:"biz_id,omitempty"`
	Detail   string `json:"detail"`
}

// Result 是单个检查项的对账结果。
type Result struct {
	Check   string     `json:"check"`
	Count   int64      `json:"count"`
	Samples []Mismatch `json:"samples,omitempty"`
}

// Runner 执行一轮只读对账。
type Runner struct {
	// db 连接玩家分片 keyspace（或本地单库），包含 wallet/mail/player 等表。
	db *gorm.DB
	// globalDB 连接 global keyspace（或与 db 相同），用于查询 payment_order。
	globalDB    *gorm.DB
	logger      *zap.Logger
	batchSize   int
	sampleLimit int
}

// New 创建 Runner；globalDB 为空时复用 db，兼容本地单库。
func New(db, globalDB *gorm.DB, logger *zap.Logger, batchSize, sampleLimit int) *Runner {
	if globalDB == nil {
		globalDB = db
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	if batchSize <= 0 {
		batchSize = 500
	}
	if sampleLimit <= 0 {
		sampleLimit = 20
	}
	return &Runner{
		db:          db,
		globalDB:    globalDB,
		logger:      logger,
		batchSize:   batchSize,
		sampleLimit: sampleLimit,
	}
}

// Run 依次执行全部检查项并更新 Prometheus 指标。
//
// 单项检查失败不会中止其他检查，最终返回合并错误，便于运维先看到已有结果。
func (r *Runner) Run(ctx context.Context) ([]Result, error) {
	start := time.Now()
	defer func() {
		metrics.ReconcileDuration.Observe(time.Since(start).Seconds())
	}()

	checks := []struct {
		name string
		fn   func(context.Context) (Result, error)
	}{
		{CheckWalletBalance, r.checkWalletBalance},
		{CheckDiamondBalance, r.checkDiamondBalance},
		{CheckStaminaBalance, r.checkStaminaBalance},
		{CheckPaymentGold, r.checkPaymentGold},
		{CheckMailGold, r.checkMailGold},
		{CheckShopDelivered, r.checkShopDelivered},
	}
	results := make([]Result, 0, len(checks))
	var errs []error
	for _, c := range checks {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, err := c.fn(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.name, err))
			continue
		}
		res.Check = c.name
		metrics.ReconcileMismatches.WithLabelValues(c.name).Set(float64(res.Count))
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

// checkWalletBalance 比较余额账户与最新一条金币流水的 balance_after。
//
// 只比较存在流水的账户；账本启用 retention 清理后，纯历史账户不再误报。
func (r *Runner) checkWalletBalance(ctx context.Context) (Result, error) {
	db := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	const from = `FROM gold_account a
JOIN gold_ledger l ON l.id = (
    SELECT l2.id FROM gold_ledger l2 WHERE l2.player_id = a.player_id ORDER BY l2.id DESC LIMIT 1
)
WHERE a.balance <> l.balance_after`
	var res Result
	if err := db.Raw("SELECT COUNT(*) " + from).Scan(&res.Count).Error; err != nil {
		return res, err
	}
	if res.Count == 0 {
		return res, nil
	}
	var rows []struct {
		PlayerID     int64
		Balance      int64
		BalanceAfter int64
	}
	if err := db.Raw("SELECT a.player_id, a.balance, l.balance_after "+from+" ORDER BY a.player_id LIMIT ?", r.sampleLimit).
		Scan(&rows).Error; err != nil {
		return res, err
	}
	for _, row := range rows {
		res.Samples = append(res.Samples, Mismatch{
			Check:    CheckWalletBalance,
			PlayerID: row.PlayerID,
			Detail:   fmt.Sprintf("account.balance=%d ledger.balance_after=%d", row.Balance, row.BalanceAfter),
		})
	}
	return res, nil
}

// checkDiamondBalance 与金币检查一致：比较钻石账户余额与最新流水 balance_after。
// 钻石与金币分表，任一账本出现口径漂移都需要独立告警，不能合并检查掩盖差异。
func (r *Runner) checkDiamondBalance(ctx context.Context) (Result, error) {
	db := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	const from = `FROM diamond_account a
JOIN diamond_ledger l ON l.id = (
    SELECT l2.id FROM diamond_ledger l2 WHERE l2.player_id = a.player_id ORDER BY l2.id DESC LIMIT 1
)
WHERE a.balance <> l.balance_after`
	var res Result
	if err := db.Raw("SELECT COUNT(*) " + from).Scan(&res.Count).Error; err != nil {
		return res, err
	}
	if res.Count == 0 {
		return res, nil
	}
	var rows []struct {
		PlayerID     int64
		Balance      int64
		BalanceAfter int64
	}
	if err := db.Raw("SELECT a.player_id, a.balance, l.balance_after "+from+" ORDER BY a.player_id LIMIT ?", r.sampleLimit).
		Scan(&rows).Error; err != nil {
		return res, err
	}
	for _, row := range rows {
		res.Samples = append(res.Samples, Mismatch{
			Check:    CheckDiamondBalance,
			PlayerID: row.PlayerID,
			Detail:   fmt.Sprintf("diamond account.balance=%d ledger.balance_after=%d", row.Balance, row.BalanceAfter),
		})
	}
	return res, nil
}

// checkStaminaBalance 比较体力账户余额与最新流水 balance_after。
// 体力独立账本后同样存在并发写入/异常中断风险，必须与金币/钻石一样纳入只读对账。
func (r *Runner) checkStaminaBalance(ctx context.Context) (Result, error) {
	db := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	const from = `FROM stamina_account a
JOIN stamina_ledger l ON l.id = (
    SELECT l2.id FROM stamina_ledger l2 WHERE l2.player_id = a.player_id ORDER BY l2.id DESC LIMIT 1
)
WHERE a.balance <> l.balance_after`
	var res Result
	if err := db.Raw("SELECT COUNT(*) " + from).Scan(&res.Count).Error; err != nil {
		return res, err
	}
	if res.Count == 0 {
		return res, nil
	}
	var rows []struct {
		PlayerID     int64
		Balance      int64
		BalanceAfter int64
	}
	if err := db.Raw("SELECT a.player_id, a.balance, l.balance_after "+from+" ORDER BY a.player_id LIMIT ?", r.sampleLimit).
		Scan(&rows).Error; err != nil {
		return res, err
	}
	for _, row := range rows {
		res.Samples = append(res.Samples, Mismatch{
			Check:    CheckStaminaBalance,
			PlayerID: row.PlayerID,
			Detail:   fmt.Sprintf("stamina account.balance=%d ledger.balance_after=%d", row.Balance, row.BalanceAfter),
		})
	}
	return res, nil
}

// checkShopDelivered 检查已发货的商店订单是否都有对应 wallet 扣款流水。
// shop_order 与 gold_ledger/diamond_ledger 同在玩家分片 keyspace，可按 player_id 本地 join；
// 缺少扣款流水说明订单未真实付费即发货，或上游绕过账本，属于资金风险。
func (r *Runner) checkShopDelivered(ctx context.Context) (Result, error) {
	db := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	const from = `FROM shop_order o
LEFT JOIN gold_ledger gl ON o.currency = 'gold' AND gl.player_id = o.player_id
    AND gl.biz_type = 'shop_purchase' AND gl.biz_id = CONCAT('shop:', o.id)
LEFT JOIN diamond_ledger dl ON o.currency = 'diamond' AND dl.player_id = o.player_id
    AND dl.biz_type = 'shop_purchase' AND dl.biz_id = CONCAT('shop:', o.id)
WHERE o.status = 'delivered' AND o.price > 0 AND gl.id IS NULL AND dl.id IS NULL`
	var res Result
	if err := db.Raw("SELECT COUNT(*) " + from).Scan(&res.Count).Error; err != nil {
		return res, err
	}
	if res.Count == 0 {
		return res, nil
	}
	var rows []struct {
		PlayerID int64
		ID       string
		Currency string
		Price    int64
	}
	if err := db.Raw("SELECT o.player_id, o.id, o.currency, o.price "+from+" ORDER BY o.player_id, o.id LIMIT ?", r.sampleLimit).
		Scan(&rows).Error; err != nil {
		return res, err
	}
	for _, row := range rows {
		res.Samples = append(res.Samples, Mismatch{
			Check:    CheckShopDelivered,
			PlayerID: row.PlayerID,
			BizID:    "shop:" + row.ID,
			Detail: fmt.Sprintf("order delivered but wallet ledger missing, currency=%s price=%d",
				row.Currency, row.Price),
		})
	}
	return res, nil
}

// checkPaymentGold 检查已交付且应入账金币的订单是否都能在账本中找到幂等流水。
//
// payment_order 位于 global keyspace，gold_ledger 位于玩家分片 keyspace；
// 因此先按 id 游标扫描订单，再按 (player_id, order_id) 精确查询账本，兼容 Vitess 路由。
func (r *Runner) checkPaymentGold(ctx context.Context) (Result, error) {
	globalDB := r.globalDB.WithContext(ctx).Clauses(dbresolver.Write)
	playerDB := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	var res Result
	lastID := ""
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		var orders []struct {
			ID       string
			PlayerID int64
			Gold     int64
		}
		err := globalDB.Raw(
			`SELECT id, player_id, gold FROM payment_order
			 WHERE status = 'delivered' AND gold > 0 AND id > ?
			 ORDER BY id ASC LIMIT ?`, lastID, r.batchSize,
		).Scan(&orders).Error
		if err != nil {
			return res, err
		}
		if len(orders) == 0 {
			return res, nil
		}
		for _, o := range orders {
			lastID = o.ID
			var ledgerID int64
			err := playerDB.Raw(
				`SELECT id FROM gold_ledger
				 WHERE player_id = ? AND biz_type = 'payment' AND biz_id = ? LIMIT 1`,
				o.PlayerID, o.ID,
			).Scan(&ledgerID).Error
			if err != nil {
				return res, err
			}
			if ledgerID != 0 {
				continue
			}
			res.Count++
			if len(res.Samples) < r.sampleLimit {
				res.Samples = append(res.Samples, Mismatch{
					Check:    CheckPaymentGold,
					PlayerID: o.PlayerID,
					BizID:    o.ID,
					Detail:   fmt.Sprintf("order delivered but gold_ledger missing, gold=%d", o.Gold),
				})
			}
		}
		if len(orders) < r.batchSize {
			return res, nil
		}
	}
}

// checkMailGold 检查已发放金币的邮件是否都有对应 wallet 流水。
//
// mail/player_mail/gold_ledger 同属玩家分片 keyspace，可按 player_id 对齐 join，
// Vitess 在每个分片内本地完成关联，无需跨分片数据搬运。
func (r *Runner) checkMailGold(ctx context.Context) (Result, error) {
	db := r.db.WithContext(ctx).Clauses(dbresolver.Write)
	const from = `FROM mail m
JOIN player_mail pm ON pm.player_id = m.player_id AND pm.mail_id = m.id
LEFT JOIN gold_ledger l ON l.player_id = m.player_id
    AND l.biz_type = 'mail_claim' AND l.biz_id = CONCAT('mail:', m.id)
WHERE m.gold > 0 AND pm.status IN ('gold_granted', 'completed') AND l.id IS NULL`
	var res Result
	if err := db.Raw("SELECT COUNT(*) " + from).Scan(&res.Count).Error; err != nil {
		return res, err
	}
	if res.Count == 0 {
		return res, nil
	}
	var rows []struct {
		PlayerID int64
		ID       int64
		Gold     int64
	}
	if err := db.Raw("SELECT m.player_id, m.id, m.gold "+from+" ORDER BY m.player_id, m.id LIMIT ?", r.sampleLimit).
		Scan(&rows).Error; err != nil {
		return res, err
	}
	for _, row := range rows {
		res.Samples = append(res.Samples, Mismatch{
			Check:    CheckMailGold,
			PlayerID: row.PlayerID,
			BizID:    fmt.Sprintf("mail:%d", row.ID),
			Detail:   fmt.Sprintf("mail gold granted but gold_ledger missing, gold=%d", row.Gold),
		})
	}
	return res, nil
}
