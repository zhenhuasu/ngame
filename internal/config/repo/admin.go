package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/internal/config/model"
	"ngame/pkg/mysql"
)

// ErrVersionConflict 表示发布/回滚时 expected_version 与当前版本不一致，或并发写入抢占同一版本号。
var ErrVersionConflict = errors.New("config version conflict")

// CurrentConfigVersion 返回某个非关卡配置当前的最新版本号；从未发布过返回 0。
func (r *Repository) CurrentConfigVersion(ctx context.Context, configType, configKey string) (int32, error) {
	var maxVersion *int32
	err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.ConfigVersion{}).
		Where("config_type = ? AND config_key = ?", configType, configKey).
		Select("MAX(version)").Scan(&maxVersion).Error
	if err != nil {
		return 0, err
	}
	if maxVersion == nil {
		return 0, nil
	}
	return *maxVersion, nil
}

// GetConfigVersion 读取指定版本快照；不存在返回 (nil, nil)。
func (r *Repository) GetConfigVersion(ctx context.Context, configType, configKey string, version int32) (*model.ConfigVersion, error) {
	var row model.ConfigVersion
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("config_type = ? AND config_key = ? AND version = ?", configType, configKey, version).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetStageVersion 读取关卡指定历史版本快照；不存在返回 (nil, nil)。
func (r *Repository) GetStageVersion(ctx context.Context, stageID, version int32) (*model.StageConfigVersion, error) {
	var row model.StageConfigVersion
	err := mysql.Primary(r.db.WithContext(ctx)).
		Where("stage_id = ? AND version = ?", stageID, version).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListGenericVersions 按版本倒序分页读取配置历史快照。
func (r *Repository) ListGenericVersions(ctx context.Context, configType, configKey string, beforeVersion int32, limit int) ([]model.ConfigVersion, error) {
	q := mysql.Primary(r.db.WithContext(ctx)).Where("config_type = ? AND config_key = ?", configType, configKey)
	if beforeVersion > 0 {
		q = q.Where("version < ?", beforeVersion)
	}
	var rows []model.ConfigVersion
	err := q.Order("version DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ListStageVersions 按版本倒序分页读取关卡历史快照。
func (r *Repository) ListStageVersions(ctx context.Context, stageID, beforeVersion int32, limit int) ([]model.StageConfigVersion, error) {
	q := mysql.Primary(r.db.WithContext(ctx)).Where("stage_id = ?", stageID)
	if beforeVersion > 0 {
		q = q.Where("version < ?", beforeVersion)
	}
	var rows []model.StageConfigVersion
	err := q.Order("version DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// UpsertConfigVersion 幂等写入版本快照，用于存量配置回填基线版本。
func (r *Repository) UpsertConfigVersion(ctx context.Context, row *model.ConfigVersion) error {
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error
}

// MaxReleaseID 返回发布流水当前最大自增 ID，供多副本热刷新判断是否有新发布。
func (r *Repository) MaxReleaseID(ctx context.Context) (int64, error) {
	var id *int64
	if err := mysql.Primary(r.db.WithContext(ctx)).Model(&model.ConfigRelease{}).
		Select("MAX(id)").Scan(&id).Error; err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// PublishStage 在单个事务内完成关卡配置发布/回滚：校验乐观锁、写历史版本、更新当前表、记录发布流水。
//
// build 回调在拿到新版本号后被调用，用于把版本号写入 engine.Config.JSON 本体，
// 保证历史版本与运行时下发的 version 字段一致。先插入唯一版本号可防止并发双写覆盖当前表。
func (r *Repository) PublishStage(
	ctx context.Context,
	stageID, expectedVersion int32,
	release *model.ConfigRelease,
	build func(version int32) (string, error),
) (*model.StageConfig, error) {
	now := time.Now()
	var out model.StageConfig
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current model.StageConfig
		err := tx.Where("stage_id = ?", stageID).Take(&current).Error
		curVersion := int32(0)
		if err == nil {
			curVersion = current.Version
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if curVersion != expectedVersion {
			return ErrVersionConflict
		}
		newVersion := curVersion + 1
		content, err := build(newVersion)
		if err != nil {
			return err
		}
		ver := &model.StageConfigVersion{
			StageID: stageID, Version: newVersion, ConfigJSON: content, UpdatedAt: now,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(ver)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrVersionConflict
		}
		out = model.StageConfig{StageID: stageID, Version: newVersion, ConfigJSON: content, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&out).Error; err != nil {
			return err
		}
		release.FromVersion = curVersion
		release.ToVersion = newVersion
		release.CreatedAt = now
		return tx.Create(release).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PublishGeneric 在单个事务内完成非关卡配置发布/回滚：校验乐观锁、写版本快照、upsert 当前表、写发布流水。
//
// build 返回该版本标准化的配置 JSON 与对应 GORM 行；版本快照唯一键冲突视为并发写冲突，
// 从而避免两个发布请求同时覆盖当前生效配置。
func (r *Repository) PublishGeneric(
	ctx context.Context,
	configType, configKey string,
	expectedVersion int32,
	release *model.ConfigRelease,
	build func(version int32) (string, any, error),
) (*model.ConfigVersion, error) {
	now := time.Now()
	var out model.ConfigVersion
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var maxVersion *int32
		if err := tx.Model(&model.ConfigVersion{}).
			Where("config_type = ? AND config_key = ?", configType, configKey).
			Select("MAX(version)").Scan(&maxVersion).Error; err != nil {
			return err
		}
		curVersion := int32(0)
		if maxVersion != nil {
			curVersion = *maxVersion
		}
		if curVersion != expectedVersion {
			return ErrVersionConflict
		}
		newVersion := curVersion + 1
		content, row, err := build(newVersion)
		if err != nil {
			return err
		}
		out = model.ConfigVersion{
			ConfigType: configType, ConfigKey: configKey, Version: newVersion,
			ContentJSON: content, Operator: release.Operator, ApprovalID: release.ApprovalID,
			Reason: release.Reason, CreatedAt: now,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&out)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrVersionConflict
		}
		// 版本治理配置（client_version/feature_flag）没有独立的当前表，当前生效值即最新版本，
		// build 返回 row=nil 时跳过当前表 upsert。
		if row != nil {
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(row).Error; err != nil {
				return err
			}
		}
		release.FromVersion = curVersion
		release.ToVersion = newVersion
		release.CreatedAt = now
		return tx.Create(release).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
