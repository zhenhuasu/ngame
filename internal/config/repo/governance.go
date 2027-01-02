package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm/clause"

	"ngame/internal/config/model"
	"ngame/pkg/mysql"
)

// ListLatestConfigVersions 返回某配置类型每个 config_key 的最新版本快照。
//
// 版本只追加不删除，按 config_key 升序、version 倒序读取后在内存取首条，
// 兼容 SQLite/MySQL 且避免依赖窗口函数；治理配置当前生效值直接以最新版本为准。
func (r *Repository) ListLatestConfigVersions(ctx context.Context, configType string) ([]model.ConfigVersion, error) {
	var rows []model.ConfigVersion
	if err := mysql.Primary(r.db.WithContext(ctx)).
		Where("config_type = ?", configType).
		Order("config_key ASC, version DESC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]model.ConfigVersion, 0)
	seen := make(map[string]struct{})
	for _, row := range rows {
		if _, ok := seen[row.ConfigKey]; ok {
			continue
		}
		seen[row.ConfigKey] = struct{}{}
		out = append(out, row)
	}
	return out, nil
}

// seedGovernance 写入本地默认版本治理配置：只提供 1.0.0 默认不限版本，生产强更由运营发布生效。
//
// 已存在 client_version/all 任意版本时跳过，避免覆盖运营发布过的配置。
func (r *Repository) seedGovernance(ctx context.Context, now time.Time) error {
	payload := model.ClientVersionPayload{
		Platform: "all", MinVersion: "1.0.0", LatestVersion: "1.0.0",
		ForceUpdate: false, Announcement: "",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	row := model.ConfigVersion{
		ConfigType: model.ConfigTypeClientVer, ConfigKey: "all", Version: 1,
		ContentJSON: string(raw), Operator: "seed", Reason: "default client version", CreatedAt: now,
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}
