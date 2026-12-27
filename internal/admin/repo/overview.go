package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"ngame/internal/admin/model"
)

// GlobalMailView 将全服邮件领取状态与邮件内容配对，便于服务层合并展示。
type GlobalMailView struct {
	Claim model.GlobalMailClaimRead
	Mail  *model.GlobalMailRead
}

// OverviewData 是一次玩家总览查询的原始结果集合。
type OverviewData struct {
	Account       *model.AccountRead
	Profile       *model.PlayerRead
	StageProgress []model.StageProgressRead
	RewardClaims  []model.RewardClaimRead
	Items         []model.PlayerItemRead
	Towers        []model.PlayerTowerRead
	GoldBalance   int64
	DiamondBal    int64
	GoldLedger    []model.LedgerRead
	DiamondLedger []model.LedgerRead
	Mails         []model.MailRead
	GlobalMails   []GlobalMailView
	ShopOrders    []model.ShopOrderRead
	PaymentOrders []model.PaymentOrderRead
	RiskEvents    []model.RiskEventRead
}

// Overview 查询玩家跨域只读总览。
//
// 所有分片表查询都显式带 player_id 条件，确保 Vitess 路由到单分片；
// 账号与充值订单来自 global 库，余额表缺失时按 0 返回。
func (r *Repository) Overview(ctx context.Context, playerID int64, limit int) (*OverviewData, error) {
	if limit <= 0 {
		limit = 20
	}
	acc, err := r.GetAccount(ctx, playerID)
	if err != nil {
		return nil, err
	}
	out := &OverviewData{Account: acc}
	if acc == nil {
		return out, nil
	}

	var profile model.PlayerRead
	err = r.primary.WithContext(ctx).Where("id = ?", playerID).Take(&profile).Error
	if err == nil {
		out.Profile = &profile
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("stage_id ASC").Limit(limit).
		Find(&out.StageProgress).Error; err != nil {
		return nil, err
	}
	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.RewardClaims).Error; err != nil {
		return nil, err
	}
	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("item_id ASC").Limit(limit).
		Find(&out.Items).Error; err != nil {
		return nil, err
	}
	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("tower_id ASC").Limit(limit).
		Find(&out.Towers).Error; err != nil {
		return nil, err
	}

	out.GoldBalance, err = r.balance(ctx, "gold_account", playerID)
	if err != nil {
		return nil, err
	}
	out.DiamondBal, err = r.balance(ctx, "diamond_account", playerID)
	if err != nil {
		return nil, err
	}
	// 金币/钻石账本共用投影结构，但物理表不同，必须显式指定表名避免 GORM 使用默认表名。
	if err := r.primary.WithContext(ctx).Table("gold_ledger").
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.GoldLedger).Error; err != nil {
		return nil, err
	}
	if err := r.primary.WithContext(ctx).Table("diamond_ledger").
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.DiamondLedger).Error; err != nil {
		return nil, err
	}

	// 个人邮件与 player_mail 联查时必须同时带 player_id 条件，保证分片路由与数据归属一致。
	if err := r.primary.WithContext(ctx).
		Table("mail AS m").
		Select("m.id, m.player_id, m.title, m.gold, m.diamond, m.item_id, m.item_count, m.expire_at, m.created_at, "+
			"COALESCE(pm.is_read, 0) AS is_read, COALESCE(pm.claimed, 0) AS claimed, COALESCE(pm.status, 'unclaimed') AS status").
		Joins("LEFT JOIN player_mail pm ON pm.mail_id = m.id AND pm.player_id = m.player_id").
		Where("m.player_id = ?", playerID).
		Order("m.created_at DESC, m.id DESC").Limit(limit).
		Scan(&out.Mails).Error; err != nil {
		return nil, err
	}

	if err := r.globalMailViews(ctx, playerID, limit, out); err != nil {
		return nil, err
	}

	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.ShopOrders).Error; err != nil {
		return nil, err
	}
	// payment_order 位于 global keyspace，带 player_id 条件仍可命中索引。
	if err := r.global.WithContext(ctx).
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.PaymentOrders).Error; err != nil {
		return nil, err
	}
	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).Order("created_at DESC, id DESC").Limit(limit).
		Find(&out.RiskEvents).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// balance 查询金币/钻石余额表；账户行不存在表示余额为 0。
func (r *Repository) balance(ctx context.Context, table string, playerID int64) (int64, error) {
	var row struct {
		Balance int64 `gorm:"column:balance"`
	}
	err := r.primary.WithContext(ctx).Table(table).
		Select("balance").Where("player_id = ?", playerID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return row.Balance, nil
}

// globalMailViews 先按玩家查询全服邮件领取状态，再按 ID 批量回查 global 邮件内容。
func (r *Repository) globalMailViews(ctx context.Context, playerID int64, limit int, out *OverviewData) error {
	var claims []model.GlobalMailClaimRead
	if err := r.primary.WithContext(ctx).
		Where("player_id = ?", playerID).
		Order("updated_at DESC, global_mail_id DESC").Limit(limit).
		Find(&claims).Error; err != nil {
		return err
	}
	if len(claims) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(claims))
	for _, c := range claims {
		ids = append(ids, c.GlobalMailID)
	}
	var mails []model.GlobalMailRead
	if err := r.global.WithContext(ctx).
		Select("id", "title", "reward_json", "expire_at", "created_at").
		Where("id IN ?", ids).Find(&mails).Error; err != nil {
		return err
	}
	byID := make(map[int64]*model.GlobalMailRead, len(mails))
	for i := range mails {
		byID[mails[i].ID] = &mails[i]
	}
	for _, c := range claims {
		if m := byID[c.GlobalMailID]; m != nil {
			out.GlobalMails = append(out.GlobalMails, GlobalMailView{Claim: c, Mail: m})
		}
	}
	return nil
}
