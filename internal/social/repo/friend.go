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

// GetFriendRequestByPair 查询指定方向的历史申请；不存在返回 (nil, nil)。
func (r *Repository) GetFriendRequestByPair(ctx context.Context, from, to int64) (*model.FriendRequest, error) {
	var row model.FriendRequest
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("from_player_id = ? AND to_player_id = ?", from, to).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetFriendRequest 按 ID 查询好友申请。
func (r *Repository) GetFriendRequest(ctx context.Context, id int64) (*model.FriendRequest, error) {
	var row model.FriendRequest
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// SaveFriendRequest 创建或更新好友申请，返回处于 pending 状态的记录。
func (r *Repository) SaveFriendRequest(ctx context.Context, row *model.FriendRequest) error {
	existing, err := r.GetFriendRequestByPair(ctx, row.FromPlayerID, row.ToPlayerID)
	if err != nil {
		return err
	}
	if existing == nil {
		return r.db.WithContext(ctx).Create(row).Error
	}
	existing.Message = row.Message
	existing.Status = row.Status
	existing.UpdatedAt = row.UpdatedAt
	row.ID = existing.ID
	row.CreatedAt = existing.CreatedAt
	return r.db.WithContext(ctx).Model(existing).
		Updates(map[string]any{
			"message":    existing.Message,
			"status":     existing.Status,
			"updated_at": existing.UpdatedAt,
		}).Error
}

// UpdateFriendRequest 更新好友申请状态。
func (r *Repository) UpdateFriendRequest(ctx context.Context, row *model.FriendRequest) error {
	return r.db.WithContext(ctx).Model(&model.FriendRequest{}).
		Where("id = ?", row.ID).
		Updates(map[string]any{"status": row.Status, "updated_at": row.UpdatedAt}).Error
}

// ListFriendRequests 按方向列出好友申请。
func (r *Repository) ListFriendRequests(ctx context.Context, playerID int64, direction string, limit int) ([]model.FriendRequest, error) {
	q := r.db.WithContext(ctx)
	switch direction {
	case "outbox":
		q = q.Where("from_player_id = ?", playerID)
	case "all":
		q = q.Where("from_player_id = ? OR to_player_id = ?", playerID, playerID)
	default:
		q = q.Where("to_player_id = ?", playerID)
	}
	var rows []model.FriendRequest
	err := q.Order("updated_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// AreFriends 判断两个玩家是否已是好友。
func (r *Repository) AreFriends(ctx context.Context, a, b int64) (bool, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendRelation{}).
		Where("player_id = ? AND friend_id = ?", a, b).Count(&count).Error
	return count > 0, err
}

// CreateFriendPair 双向写入好友关系；重复写入由复合主键幂等忽略。
func (r *Repository) CreateFriendPair(ctx context.Context, a, b int64, now time.Time) error {
	rows := []model.FriendRelation{
		{PlayerID: a, FriendID: b, CreatedAt: now},
		{PlayerID: b, FriendID: a, CreatedAt: now},
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

// DeleteFriendPair 删除两个玩家的好友关系，并清理双向待处理申请。
func (r *Repository) DeleteFriendPair(ctx context.Context, a, b int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("(player_id = ? AND friend_id = ?) OR (player_id = ? AND friend_id = ?)", a, b, b, a).
			Delete(&model.FriendRelation{}).Error; err != nil {
			return err
		}
		return tx.Model(&model.FriendRequest{}).
			Where("((from_player_id = ? AND to_player_id = ?) OR (from_player_id = ? AND to_player_id = ?)) AND status = ?",
				a, b, b, a, "pending").
			Updates(map[string]any{"status": "cancelled", "updated_at": time.Now()}).Error
	})
}

// ListFriendRelations 返回玩家好友关系行（按建立时间倒序）。
func (r *Repository) ListFriendRelations(ctx context.Context, playerID int64, limit int) ([]model.FriendRelation, error) {
	var rows []model.FriendRelation
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).
		Order("created_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// CountFriends 返回好友数量，用于检查好友上限。
func (r *Repository) CountFriends(ctx context.Context, playerID int64) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendRelation{}).Where("player_id = ?", playerID).Count(&count).Error
	return count, err
}

// IsBlacklisted 判断 owner 是否已拉黑 target。
func (r *Repository) IsBlacklisted(ctx context.Context, owner, target int64) (bool, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendBlacklist{}).
		Where("player_id = ? AND blocked_player_id = ?", owner, target).Count(&count).Error
	return count > 0, err
}

// BlockPlayer 写入黑名单并解除双向好友关系。
func (r *Repository) BlockPlayer(ctx context.Context, playerID, targetID int64, reason string, now time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := model.FriendBlacklist{
			PlayerID: playerID, BlockedPlayerID: targetID, Reason: reason, CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "player_id"}, {Name: "blocked_player_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"reason"}),
		}).Create(&row).Error; err != nil {
			return err
		}
		if err := tx.Where("(player_id = ? AND friend_id = ?) OR (player_id = ? AND friend_id = ?)",
			playerID, targetID, targetID, playerID).Delete(&model.FriendRelation{}).Error; err != nil {
			return err
		}
		return tx.Model(&model.FriendRequest{}).
			Where("((from_player_id = ? AND to_player_id = ?) OR (from_player_id = ? AND to_player_id = ?)) AND status = ?",
				playerID, targetID, targetID, playerID, "pending").
			Updates(map[string]any{"status": "cancelled", "updated_at": now}).Error
	})
}

// UnblockPlayer 移除黑名单项；不存在时也视为成功（幂等）。
func (r *Repository) UnblockPlayer(ctx context.Context, playerID, targetID int64) error {
	return r.db.WithContext(ctx).
		Where("player_id = ? AND blocked_player_id = ?", playerID, targetID).
		Delete(&model.FriendBlacklist{}).Error
}

// ListBlacklist 列出玩家黑名单。
func (r *Repository) ListBlacklist(ctx context.Context, playerID int64, limit int) ([]model.FriendBlacklist, error) {
	var rows []model.FriendBlacklist
	err := r.db.WithContext(ctx).Where("player_id = ?", playerID).
		Order("created_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// GetFriendGiftByDaily 查询当日双方赠礼记录；不存在返回 (nil, nil)。
func (r *Repository) GetFriendGiftByDaily(ctx context.Context, from, to int64, date string) (*model.FriendGift, error) {
	var row model.FriendGift
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("from_player_id = ? AND to_player_id = ? AND gift_date = ?", from, to, date).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateFriendGift 幂等创建赠礼记录；唯一键冲突时返回已存在记录且 created=false。
func (r *Repository) CreateFriendGift(ctx context.Context, row *model.FriendGift) (created bool, existing *model.FriendGift, err error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected > 0 {
		return true, row, nil
	}
	existing, err = r.GetFriendGiftByDaily(ctx, row.FromPlayerID, row.ToPlayerID, row.GiftDate)
	return false, existing, err
}

// GetFriendGift 按 ID 查询赠礼。
func (r *Repository) GetFriendGift(ctx context.Context, id int64) (*model.FriendGift, error) {
	var row model.FriendGift
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpdateFriendGiftStatus 更新赠礼入账状态。
func (r *Repository) UpdateFriendGiftStatus(ctx context.Context, id int64, status string) error {
	return r.db.WithContext(ctx).Model(&model.FriendGift{}).Where("id = ?", id).
		Updates(map[string]any{"status": status, "updated_at": time.Now()}).Error
}

// CountFriendGiftsBySenderDate 统计玩家作为赠送方在某日的赠礼次数（任意状态都占配额，防止刷接口）。
func (r *Repository) CountFriendGiftsBySenderDate(ctx context.Context, playerID int64, date string) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendGift{}).
		Where("from_player_id = ? AND gift_date = ?", playerID, date).Count(&count).Error
	return count, err
}

// CountFriendGiftsByReceiverDate 统计玩家作为接收方在某日收到的赠礼次数（排除 failed 以便重试）。
func (r *Repository) CountFriendGiftsByReceiverDate(ctx context.Context, playerID int64, date string) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendGift{}).
		Where("to_player_id = ? AND gift_date = ? AND status <> ?", playerID, date, "failed").Count(&count).Error
	return count, err
}

// ListPendingReceivedGifts 列出待入账的收到赠礼，按创建时间升序便于优先补偿旧记录。
func (r *Repository) ListPendingReceivedGifts(ctx context.Context, playerID int64) ([]model.FriendGift, error) {
	var rows []model.FriendGift
	err := r.db.WithContext(ctx).
		Where("to_player_id = ? AND status IN ?", playerID, []string{"pending", "failed"}).
		Order("id ASC").Limit(100).Find(&rows).Error
	return rows, err
}

// ListFriendGifts 列出收到或送出的赠礼记录。
func (r *Repository) ListFriendGifts(ctx context.Context, playerID int64, received bool, limit int) ([]model.FriendGift, error) {
	var rows []model.FriendGift
	q := r.db.WithContext(ctx)
	if received {
		q = q.Where("to_player_id = ?", playerID)
	} else {
		q = q.Where("from_player_id = ?", playerID)
	}
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// CountFriendRequestsBySenderSince 统计发送方在指定时间之后创建/重发的好友申请数，用于每日申请限额。
func (r *Repository) CountFriendRequestsBySenderSince(ctx context.Context, fromPlayerID int64, since time.Time) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.FriendRequest{}).
		Where("from_player_id = ? AND updated_at >= ?", fromPlayerID, since).Count(&count).Error
	return count, err
}
