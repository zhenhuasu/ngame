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

// Guild 相关状态常量。
const (
	GuildStatusActive    = "active"
	GuildStatusDisband   = "disbanded"
	GuildJoinOpen        = "open"
	GuildJoinApproval    = "approval"
	GuildRoleLeader      = "leader"
	GuildRoleOfficer     = "officer"
	GuildRoleMember      = "member"
	ApplicationPending   = "pending"
	ApplicationApproved  = "approved"
	ApplicationRejected  = "rejected"
	ApplicationCancelled = "cancelled"
	DonationPending      = "pending"
	DonationPaid         = "paid"
	DonationFailed       = "failed"
)

// CreateGuildWithLeader 在同一事务中创建公会并把创建者写入为会长。
//
// 团队成员表以 player_id 为主键，保证同一玩家只能属于一个公会；
// 事务内同时写入两条记录，避免出现“公会存在但无会长/成员”的半成品状态。
func (r *Repository) CreateGuildWithLeader(ctx context.Context, guild *model.Guild, leader *model.GuildMember) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(guild).Error; err != nil {
			return err
		}
		leader.GuildID = guild.ID
		if err := tx.Create(leader).Error; err != nil {
			return err
		}
		return nil
	})
}

// GetGuild 按 ID 查询公会；不存在返回 (nil, nil)。
func (r *Repository) GetGuild(ctx context.Context, id int64) (*model.Guild, error) {
	var row model.Guild
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ? AND status = ?", id, GuildStatusActive).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetGuildByName 按名称查询有效公会；不存在返回 (nil, nil)。
func (r *Repository) GetGuildByName(ctx context.Context, name string) (*model.Guild, error) {
	var row model.Guild
	err := mysql.Primary(r.db.WithContext(ctx)).Where("name = ? AND status = ?", name, GuildStatusActive).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetGuildMember 查询玩家所在公会成员行；未加入返回 (nil, nil)。
func (r *Repository) GetGuildMember(ctx context.Context, playerID int64) (*model.GuildMember, error) {
	var row model.GuildMember
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ?", playerID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetGuildMemberInGuild 查询指定公会内成员；不存在返回 (nil, nil)。
func (r *Repository) GetGuildMemberInGuild(ctx context.Context, guildID, playerID int64) (*model.GuildMember, error) {
	var row model.GuildMember
	err := mysql.Primary(r.db.WithContext(ctx)).Where("guild_id = ? AND player_id = ?", guildID, playerID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListGuildMembers 分页列出公会成员（按贡献倒序）。
func (r *Repository) ListGuildMembers(ctx context.Context, guildID int64, limit int) ([]model.GuildMember, error) {
	var rows []model.GuildMember
	err := r.db.WithContext(ctx).Where("guild_id = ?", guildID).
		Order("contribution DESC, joined_at ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListGuilds 按关键字分页列出有效公会。
func (r *Repository) ListGuilds(ctx context.Context, keyword string, limit, offset int) ([]model.Guild, error) {
	q := r.db.WithContext(ctx).Where("status = ?", GuildStatusActive)
	if keyword != "" {
		q = q.Where("name LIKE ?", "%"+keyword+"%")
	}
	var rows []model.Guild
	err := q.Order("level DESC, member_count DESC, id ASC").Limit(limit).Offset(offset).Find(&rows).Error
	return rows, err
}

// CountGuildMembers 返回公会当前成员数，用于人数上限校验。
func (r *Repository) CountGuildMembers(ctx context.Context, guildID int64) (int64, error) {
	var count int64
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.GuildMember{}).Where("guild_id = ?", guildID).Count(&count).Error
	return count, err
}

// UpdateGuild 更新公会公告/加入方式等可编辑字段，并同步成员数。
func (r *Repository) UpdateGuild(ctx context.Context, guild *model.Guild) error {
	return r.db.WithContext(ctx).Model(&model.Guild{}).Where("id = ?", guild.ID).
		Updates(map[string]any{
			"notice":       guild.Notice,
			"join_type":    guild.JoinType,
			"member_count": guild.MemberCount,
			"updated_at":   guild.UpdatedAt,
		}).Error
}

// UpdateGuildLevel 更新公会经验与等级。
func (r *Repository) UpdateGuildLevel(ctx context.Context, guildID int64, exp int64, level int32) error {
	return r.db.WithContext(ctx).Model(&model.Guild{}).Where("id = ?", guildID).
		Updates(map[string]any{"exp": exp, "level": level, "updated_at": time.Now()}).Error
}

// UpdateMemberRole 更新成员角色。
func (r *Repository) UpdateMemberRole(ctx context.Context, guildID, playerID int64, role string) error {
	return r.db.WithContext(ctx).Model(&model.GuildMember{}).
		Where("guild_id = ? AND player_id = ?", guildID, playerID).
		Update("role", role).Error
}

// DeleteGuildMember 移除成员并同步成员计数。
func (r *Repository) DeleteGuildMember(ctx context.Context, guildID, playerID int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("guild_id = ? AND player_id = ?", guildID, playerID).Delete(&model.GuildMember{}).Error; err != nil {
			return err
		}
		return syncGuildMemberCount(tx, guildID)
	})
}

// SyncGuildMemberCount 根据成员表重新汇总公会人数，避免并发加入/退出导致计数漂移。
func (r *Repository) SyncGuildMemberCount(ctx context.Context, guildID int64) error {
	return syncGuildMemberCount(r.db.WithContext(ctx), guildID)
}

func syncGuildMemberCount(tx *gorm.DB, guildID int64) error {
	var count int64
	if err := tx.Model(&model.GuildMember{}).Where("guild_id = ?", guildID).Count(&count).Error; err != nil {
		return err
	}
	return tx.Model(&model.Guild{}).Where("id = ?", guildID).
		Updates(map[string]any{"member_count": count, "updated_at": time.Now()}).Error
}

// DisbandGuild 解散公会：标记状态并清理成员与待处理申请，保留实体用于审计追溯。
func (r *Repository) DisbandGuild(ctx context.Context, guildID int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Guild{}).Where("id = ?", guildID).
			Updates(map[string]any{"status": GuildStatusDisband, "member_count": 0, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := tx.Where("guild_id = ?", guildID).Delete(&model.GuildMember{}).Error; err != nil {
			return err
		}
		return tx.Model(&model.GuildApplication{}).
			Where("guild_id = ? AND status = ?", guildID, ApplicationPending).
			Updates(map[string]any{"status": ApplicationCancelled, "updated_at": time.Now()}).Error
	})
}

// TransferGuildLeader 在事务中交换会长与目标成员的角色，保证同时只有一个会长。
func (r *Repository) TransferGuildLeader(ctx context.Context, guildID, oldLeaderID, newLeaderID int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.GuildMember{}).
			Where("guild_id = ? AND player_id = ?", guildID, oldLeaderID).
			Update("role", GuildRoleMember).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.GuildMember{}).
			Where("guild_id = ? AND player_id = ?", guildID, newLeaderID).
			Update("role", GuildRoleLeader).Error; err != nil {
			return err
		}
		return tx.Model(&model.Guild{}).Where("id = ?", guildID).
			Updates(map[string]any{"leader_id": newLeaderID, "updated_at": time.Now()}).Error
	})
}

// GetGuildApplicationByPair 查询玩家对公会的申请记录；不存在返回 (nil, nil)。
func (r *Repository) GetGuildApplicationByPair(ctx context.Context, guildID, playerID int64) (*model.GuildApplication, error) {
	var row model.GuildApplication
	err := mysql.Primary(r.db.WithContext(ctx)).Where("guild_id = ? AND player_id = ?", guildID, playerID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetGuildApplication 按 ID 查询入会申请。
func (r *Repository) GetGuildApplication(ctx context.Context, id int64) (*model.GuildApplication, error) {
	var row model.GuildApplication
	err := mysql.Primary(r.db.WithContext(ctx)).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// SaveGuildApplication 创建或重置申请记录，避免同一玩家重复占多条行。
func (r *Repository) SaveGuildApplication(ctx context.Context, row *model.GuildApplication) error {
	existing, err := r.GetGuildApplicationByPair(ctx, row.GuildID, row.PlayerID)
	if err != nil {
		return err
	}
	if existing == nil {
		return r.db.WithContext(ctx).Create(row).Error
	}
	row.ID = existing.ID
	row.CreatedAt = existing.CreatedAt
	return r.db.WithContext(ctx).Model(existing).Updates(map[string]any{
		"message": row.Message, "status": row.Status, "updated_at": row.UpdatedAt,
	}).Error
}

// UpdateGuildApplicationStatus 更新申请状态。
func (r *Repository) UpdateGuildApplicationStatus(ctx context.Context, id int64, status string) error {
	return r.db.WithContext(ctx).Model(&model.GuildApplication{}).Where("id = ?", id).
		Updates(map[string]any{"status": status, "updated_at": time.Now()}).Error
}

// ListGuildApplications 列出公会的申请（可按状态过滤）。
func (r *Repository) ListGuildApplications(ctx context.Context, guildID int64, status string, limit int) ([]model.GuildApplication, error) {
	q := r.db.WithContext(ctx).Where("guild_id = ?", guildID)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	var rows []model.GuildApplication
	err := q.Order("updated_at DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// JoinGuildAtomically 在事务中校验成员人数上限并把玩家加入公会。
//
// 并发加入时成员数可能竞争，这里通过重新计数 + 条件检查尽量收缩窗口；
// player_id 主键唯一约束保证同一玩家不会被两个公会同时写入。
func (r *Repository) JoinGuildAtomically(ctx context.Context, guildID, playerID int64, role string, maxMembers int) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var g model.Guild
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND status = ?", guildID, GuildStatusActive).Take(&g).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		var count int64
		if err := tx.Model(&model.GuildMember{}).Where("guild_id = ?", guildID).Count(&count).Error; err != nil {
			return err
		}
		limit := int(g.MaxMembers)
		if maxMembers > 0 && (limit <= 0 || maxMembers < limit) {
			limit = maxMembers
		}
		if limit > 0 && count >= int64(limit) {
			return ErrGuildFull
		}
		member := model.GuildMember{PlayerID: playerID, GuildID: guildID, Role: role, JoinedAt: time.Now()}
		if err := tx.Create(&member).Error; err != nil {
			if isDuplicateKey(err) {
				return ErrAlreadyInGuild
			}
			return err
		}
		return tx.Model(&model.Guild{}).Where("id = ?", guildID).
			Updates(map[string]any{"member_count": count + 1, "updated_at": time.Now()}).Error
	})
}

// GetGuildDonationByDate 查询玩家当日捐献记录；不存在返回 (nil, nil)。
func (r *Repository) GetGuildDonationByDate(ctx context.Context, playerID int64, date string) (*model.GuildDonation, error) {
	var row model.GuildDonation
	err := mysql.Primary(r.db.WithContext(ctx)).Where("player_id = ? AND donate_date = ?", playerID, date).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateGuildDonation 幂等创建当日捐献占位；唯一键冲突时返回已存在记录。
func (r *Repository) CreateGuildDonation(ctx context.Context, row *model.GuildDonation) (bool, *model.GuildDonation, error) {
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected > 0 {
		return true, row, nil
	}
	existing, err := r.GetGuildDonationByDate(ctx, row.PlayerID, row.DonateDate)
	return false, existing, err
}

// UpdateGuildDonationStatus 更新捐献状态。
func (r *Repository) UpdateGuildDonationStatus(ctx context.Context, id int64, status string) error {
	return r.db.WithContext(ctx).Model(&model.GuildDonation{}).Where("id = ?", id).
		Update("status", status).Error
}

// CompleteGuildDonation 在扣款成功后原子推进捐献状态、成员贡献与公会经验等级。
//
// 状态更新带 status != paid 条件，并将是否实际推进通过 applied 返回：
// 并发请求或扣款成功后重试时，wallet 幂等返回 duplicate，若这里无条件累加会导致贡献与公会经验双计。
func (r *Repository) CompleteGuildDonation(ctx context.Context, donation *model.GuildDonation, guildExpPerLevel int64) (level int32, exp int64, contribution int64, applied bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.GuildDonation{}).
			Where("id = ? AND status <> ?", donation.ID, DonationPaid).
			Update("status", DonationPaid)
		if res.Error != nil {
			return res.Error
		}
		applied = res.RowsAffected > 0
		if applied {
			if err := tx.Model(&model.GuildMember{}).
				Where("player_id = ? AND guild_id = ?", donation.PlayerID, donation.GuildID).
				Update("contribution", gorm.Expr("contribution + ?", donation.Contribution)).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Guild{}).Where("id = ?", donation.GuildID).
				Updates(map[string]any{"exp": gorm.Expr("exp + ?", donation.ExpGain), "updated_at": time.Now()}).Error; err != nil {
				return err
			}
		}
		var g model.Guild
		if err := tx.Where("id = ?", donation.GuildID).Take(&g).Error; err != nil {
			return err
		}
		perLevel := guildExpPerLevel
		if perLevel <= 0 {
			perLevel = 1000
		}
		level = int32(g.Exp/perLevel) + 1
		if level > 100 {
			level = 100
		}
		if err := tx.Model(&model.Guild{}).Where("id = ?", donation.GuildID).
			Update("level", level).Error; err != nil {
			return err
		}
		exp = g.Exp
		var m model.GuildMember
		if err := tx.Where("player_id = ? AND guild_id = ?", donation.PlayerID, donation.GuildID).Take(&m).Error; err != nil {
			return err
		}
		contribution = m.Contribution
		return nil
	})
	return level, exp, contribution, applied, err
}

// ErrGuildFull 表示公会成员已满。
var ErrGuildFull = errors.New("guild full")

// ErrAlreadyInGuild 表示玩家已经加入某个公会。
var ErrAlreadyInGuild = errors.New("already in guild")

// isDuplicateKey 判断数据库唯一键冲突，兼容 MySQL 与 SQLite 单测驱动。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return containsAny(msg, "Duplicate entry", "UNIQUE constraint failed", "duplicate key")
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
