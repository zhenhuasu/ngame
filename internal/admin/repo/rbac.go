package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/admin/model"
)

// ErrAdminUsernameExists 表示创建管理员时用户名已存在。
var ErrAdminUsernameExists = errors.New("admin username already exists")

// ErrLastSuperAdmin 表示操作会移除最后一个启用态 super_admin。
var ErrLastSuperAdmin = errors.New("cannot remove last active super_admin")

// SeedAdminRoles 幂等同步内置角色及其权限点。
//
// 内置角色权限由代码定义，启动时以代码为准覆盖权限关联，确保新增权限点能随版本生效；
// 角色描述只在首次创建时写入，避免覆盖运营自定义说明。
func (r *Repository) SeedAdminRoles(ctx context.Context, roles []model.AdminRole, perms map[string][]string) error {
	return r.global.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, role := range roles {
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "code"}},
				DoUpdates: clause.AssignmentColumns([]string{"name", "description"}),
			}).Create(&role).Error; err != nil {
				return err
			}
			if err := tx.Where("role_code = ?", role.Code).Delete(&model.AdminRolePermission{}).Error; err != nil {
				return err
			}
			list := perms[role.Code]
			if len(list) == 0 {
				continue
			}
			rows := make([]model.AdminRolePermission, 0, len(list))
			for _, p := range list {
				rows = append(rows, model.AdminRolePermission{RoleCode: role.Code, Permission: p})
			}
			if err := tx.Create(&rows).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// GetAdminUserByUsername 按用户名查询管理员；不存在返回 (nil, nil)。
func (r *Repository) GetAdminUserByUsername(ctx context.Context, username string) (*model.AdminUser, error) {
	var u model.AdminUser
	err := r.global.WithContext(ctx).Where("username = ?", username).Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetAdminUserByID 按主键查询管理员；不存在返回 (nil, nil)。
func (r *Repository) GetAdminUserByID(ctx context.Context, id int64) (*model.AdminUser, error) {
	var u model.AdminUser
	err := r.global.WithContext(ctx).Where("id = ?", id).Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// ListAdminUsers 按主键升序返回管理员列表。
func (r *Repository) ListAdminUsers(ctx context.Context, limit int) ([]model.AdminUser, error) {
	var rows []model.AdminUser
	err := r.global.WithContext(ctx).Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// CreateAdminUser 创建管理员并写入角色关联；用户名冲突返回 ErrAdminUsernameExists。
func (r *Repository) CreateAdminUser(ctx context.Context, u *model.AdminUser, roles []string) error {
	err := r.global.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.AdminUser{}).Where("username = ?", u.Username).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrAdminUsernameExists
		}
		if err := tx.Create(u).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return ErrAdminUsernameExists
			}
			return err
		}
		for _, code := range roles {
			if err := tx.Create(&model.AdminUserRole{AdminUserID: u.ID, RoleCode: code}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// UpdateAdminStatus 更新管理员启用状态。
func (r *Repository) UpdateAdminStatus(ctx context.Context, id int64, status string, now time.Time) error {
	return r.global.WithContext(ctx).Model(&model.AdminUser{}).
		Where("id = ?", id).Updates(map[string]any{"status": status, "updated_at": now}).Error
}

// SetAdminStatusGuarded 更新管理员状态，并在事务内锁定其他启用态超管后再判断最后超管保护。
//
// 先计数再更新的拆分写法在并发下可能让两个管理员同时禁用掉最后的两个超管；
// 这里把状态检查与更新放进同一事务，并通过行锁串行化全部超管变更。
func (r *Repository) SetAdminStatusGuarded(ctx context.Context, id int64, status string, now time.Time) error {
	return r.global.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if status == "disabled" {
			var user model.AdminUser
			if err := tx.Where("id = ?", id).Take(&user).Error; err != nil {
				return err
			}
			if user.Status == "active" {
				var superRoles int64
				if err := tx.Model(&model.AdminUserRole{}).
					Where("admin_user_id = ? AND role_code = ?", id, "super_admin").
					Count(&superRoles).Error; err != nil {
					return err
				}
				if superRoles > 0 {
					others, err := lockOtherActiveSuperAdmins(tx, id)
					if err != nil {
						return err
					}
					if others == 0 {
						return ErrLastSuperAdmin
					}
				}
			}
		}
		return tx.Model(&model.AdminUser{}).
			Where("id = ?", id).Updates(map[string]any{"status": status, "updated_at": now}).Error
	})
}

// UpdateAdminPasswordHash 更新管理员密码哈希并刷新更新时间。
func (r *Repository) UpdateAdminPasswordHash(ctx context.Context, id int64, hash string, now time.Time) error {
	return r.global.WithContext(ctx).Model(&model.AdminUser{}).
		Where("id = ?", id).Updates(map[string]any{"password_hash": hash, "updated_at": now}).Error
}

// UpdateAdminLastLogin 记录管理员最近登录时间。
func (r *Repository) UpdateAdminLastLogin(ctx context.Context, id, unix int64) error {
	return r.global.WithContext(ctx).Model(&model.AdminUser{}).
		Where("id = ?", id).Update("last_login_at", unix).Error
}

// SetAdminRolesGuarded 原子替换管理员角色关联。
//
// 当操作会移除启用态管理员的 super_admin 角色时，在事务内按与 SetAdminStatusGuarded
// 相同的顺序锁定其他启用态超管，防止并发操作把最后一个超管降级。
func (r *Repository) SetAdminRolesGuarded(ctx context.Context, id int64, roles []string) error {
	hasSuperIn := func(codes []string) bool {
		for _, code := range codes {
			if code == "super_admin" {
				return true
			}
		}
		return false
	}
	return r.global.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user model.AdminUser
		if err := tx.Where("id = ?", id).Take(&user).Error; err != nil {
			return err
		}
		if user.Status == "active" && !hasSuperIn(roles) {
			var oldRoles []string
			if err := tx.Model(&model.AdminUserRole{}).Where("admin_user_id = ?", id).
				Order("role_code ASC").Pluck("role_code", &oldRoles).Error; err != nil {
				return err
			}
			if hasSuperIn(oldRoles) {
				others, err := lockOtherActiveSuperAdmins(tx, id)
				if err != nil {
					return err
				}
				if others == 0 {
					return ErrLastSuperAdmin
				}
			}
		}
		if err := tx.Where("admin_user_id = ?", id).Delete(&model.AdminUserRole{}).Error; err != nil {
			return err
		}
		for _, code := range roles {
			if err := tx.Create(&model.AdminUserRole{AdminUserID: id, RoleCode: code}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// lockOtherActiveSuperAdmins 锁定除 excludeID 外所有启用态 super_admin 用户行并返回数量。
//
// 调用方需按 u.id 排序加锁，确保多个并发事务以相同顺序申请行锁，降低死锁概率。
func lockOtherActiveSuperAdmins(tx *gorm.DB, excludeID int64) (int64, error) {
	var ids []int64
	q := tx.Table("admin_user AS u").
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Joins("JOIN admin_user_role AS ur ON ur.admin_user_id = u.id").
		Where("ur.role_code = ? AND u.status = ?", "super_admin", "active")
	if excludeID > 0 {
		q = q.Where("u.id <> ?", excludeID)
	}
	if err := q.Order("u.id ASC").Pluck("u.id", &ids).Error; err != nil {
		return 0, err
	}
	return int64(len(ids)), nil
}

// GetAdminUserRoles 返回管理员当前角色编码集合。
func (r *Repository) GetAdminUserRoles(ctx context.Context, id int64) ([]string, error) {
	var codes []string
	err := r.global.WithContext(ctx).Model(&model.AdminUserRole{}).
		Where("admin_user_id = ?", id).Order("role_code ASC").Pluck("role_code", &codes).Error
	return codes, err
}

// GetAdminUserRolesMap 一次性返回一批管理员的角色编码，避免列表接口逐条查询角色。
func (r *Repository) GetAdminUserRolesMap(ctx context.Context, ids []int64) (map[int64][]string, error) {
	out := make(map[int64][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []model.AdminUserRole
	if err := r.global.WithContext(ctx).Where("admin_user_id IN ?", ids).
		Order("admin_user_id ASC, role_code ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.AdminUserID] = append(out[row.AdminUserID], row.RoleCode)
	}
	return out, nil
}

// ListAdminRoles 返回全部角色定义。
func (r *Repository) ListAdminRoles(ctx context.Context, order bool) ([]model.AdminRole, error) {
	var rows []model.AdminRole
	q := r.global.WithContext(ctx)
	if order {
		q = q.Order("code ASC")
	}
	err := q.Find(&rows).Error
	return rows, err
}

// GetAdminRolesByCodes 查询给定编码的角色；返回实际存在的角色集合。
func (r *Repository) GetAdminRolesByCodes(ctx context.Context, codes []string) (map[string]model.AdminRole, error) {
	out := make(map[string]model.AdminRole, len(codes))
	if len(codes) == 0 {
		return out, nil
	}
	var rows []model.AdminRole
	if err := r.global.WithContext(ctx).Where("code IN ?", codes).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Code] = row
	}
	return out, nil
}

// GetAdminRolePermissions 返回角色对应的权限点并去重。
func (r *Repository) GetAdminRolePermissions(ctx context.Context, roleCodes []string) ([]string, error) {
	if len(roleCodes) == 0 {
		return nil, nil
	}
	var perms []string
	err := r.global.WithContext(ctx).Model(&model.AdminRolePermission{}).
		Where("role_code IN ?", roleCodes).Distinct("permission").Order("permission ASC").
		Pluck("permission", &perms).Error
	return perms, err
}

// GetAdminRolePermissionsMap 返回全部角色到权限点的映射，供角色列表接口一次查询。
func (r *Repository) GetAdminRolePermissionsMap(ctx context.Context) (map[string][]string, error) {
	var rows []model.AdminRolePermission
	if err := r.global.WithContext(ctx).Order("role_code ASC, permission ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]string)
	for _, row := range rows {
		out[row.RoleCode] = append(out[row.RoleCode], row.Permission)
	}
	return out, nil
}

// CreateAdminSession 写入管理员登录会话，仅保存 token 哈希。
func (r *Repository) CreateAdminSession(ctx context.Context, sess *model.AdminSession) error {
	return r.global.WithContext(ctx).Create(sess).Error
}

// GetAdminSession 按 token 哈希查询会话；不存在返回 (nil, nil)。
func (r *Repository) GetAdminSession(ctx context.Context, tokenHash string) (*model.AdminSession, error) {
	var sess model.AdminSession
	err := r.global.WithContext(ctx).Where("token_hash = ?", tokenHash).Take(&sess).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

// RevokeAdminSession 幂等撤销单个会话；只有未撤销会话会被写入 revoked_at。
func (r *Repository) RevokeAdminSession(ctx context.Context, tokenHash string, now time.Time) error {
	return r.global.WithContext(ctx).Model(&model.AdminSession{}).
		Where("token_hash = ? AND revoked_at IS NULL", tokenHash).
		Update("revoked_at", now).Error
}

// RevokeAllAdminSessions 撤销某个管理员的全部分活会话，用于禁用账号、重置密码与角色变更后强制重登。
func (r *Repository) RevokeAllAdminSessions(ctx context.Context, adminUserID int64, now time.Time) error {
	return r.global.WithContext(ctx).Model(&model.AdminSession{}).
		Where("admin_user_id = ? AND revoked_at IS NULL", adminUserID).
		Update("revoked_at", now).Error
}
