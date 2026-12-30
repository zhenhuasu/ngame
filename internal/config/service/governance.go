package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/model"
	"ngame/pkg/version"
)

// defaultClientVersion 是未配置任何版本治理配置时的宽松默认版本：不触发强更。
const defaultClientVersion = "1.0.0"

// loadGovernanceConfig 读取并校验 client_version 与 feature_flag 的最新版本快照。
//
// 在 Load 替换内存缓存前调用，任何解析失败都会返回错误并保留旧缓存；
// 这两个类型当前生效内容直接来自 config_version 最新版本，无需独立当前表。
func (s *Service) loadGovernanceConfig(ctx context.Context) (map[string]*configv1.ClientVersionInfo, []*configv1.FeatureFlagInfo, error) {
	versionRows, err := s.repo.ListLatestConfigVersions(ctx, model.ConfigTypeClientVer)
	if err != nil {
		return nil, nil, err
	}
	versions := make(map[string]*configv1.ClientVersionInfo, len(versionRows))
	for _, row := range versionRows {
		var p model.ClientVersionPayload
		if err := json.Unmarshal([]byte(row.ContentJSON), &p); err != nil {
			return nil, nil, err
		}
		platform := strings.ToLower(strings.TrimSpace(p.Platform))
		if platform == "" {
			platform = row.ConfigKey
		}
		minVer := strings.TrimSpace(p.MinVersion)
		latestVer := strings.TrimSpace(p.LatestVersion)
		// 历史脏数据若版本号非法或 latest<min，直接拒绝加载以保留旧缓存，避免网关按错误阈值拦截。
		if (minVer != "" && !version.Valid(minVer)) || (latestVer != "" && !version.Valid(latestVer)) {
			return nil, nil, fmt.Errorf("invalid client_version %s/%s", row.ConfigType, row.ConfigKey)
		}
		if minVer != "" && latestVer != "" && version.Compare(latestVer, minVer) < 0 {
			return nil, nil, fmt.Errorf("client_version latest below min %s/%s", row.ConfigType, row.ConfigKey)
		}
		versions[row.ConfigKey] = &configv1.ClientVersionInfo{
			Platform:      platform,
			MinVersion:    minVer,
			LatestVersion: latestVer,
			ForceUpdate:   p.ForceUpdate,
			DownloadUrl:   p.DownloadURL,
			Announcement:  p.Announcement,
		}
	}
	flagRows, err := s.repo.ListLatestConfigVersions(ctx, model.ConfigTypeFeatureFlag)
	if err != nil {
		return nil, nil, err
	}
	flags := make([]*configv1.FeatureFlagInfo, 0, len(flagRows))
	for _, row := range flagRows {
		var p model.FeatureFlagPayload
		if err := json.Unmarshal([]byte(row.ContentJSON), &p); err != nil {
			return nil, nil, err
		}
		if p.Percentage < 0 || p.Percentage > 100 {
			return nil, nil, fmt.Errorf("invalid feature_flag percentage %s", row.ConfigKey)
		}
		flags = append(flags, &configv1.FeatureFlagInfo{
			Name:               row.ConfigKey,
			Enabled:            p.Enabled,
			Regions:            append([]string(nil), p.Regions...),
			WhitelistPlayerIds: append([]int64(nil), p.WhitelistPlayerIDs...),
			Percentage:         p.Percentage,
			Description:        p.Description,
		})
	}
	return versions, flags, nil
}

// GetClientVersion 返回指定平台的客户端版本强更配置；平台未配置时回退 all，仍无配置返回宽松默认。
func (s *Service) GetClientVersion(_ context.Context, req *configv1.GetClientVersionRequest) (*configv1.ClientVersionInfo, error) {
	platform := strings.ToLower(strings.TrimSpace(req.GetPlatform()))
	if platform == "" {
		platform = "all"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if info := s.clientVersions[platform]; info != nil {
		return cloneClientVersion(info), nil
	}
	if info := s.clientVersions["all"]; info != nil {
		return cloneClientVersion(info), nil
	}
	return &configv1.ClientVersionInfo{
		Platform: platform, LatestVersion: defaultClientVersion,
	}, nil
}

// cloneClientVersion 返回版本配置副本，避免调用方修改污染内存缓存。
//
// proto 消息含 sync.Mutex，不能值拷贝，这里逐字段构造副本。
func cloneClientVersion(in *configv1.ClientVersionInfo) *configv1.ClientVersionInfo {
	return &configv1.ClientVersionInfo{
		Platform:      in.GetPlatform(),
		MinVersion:    in.GetMinVersion(),
		LatestVersion: in.GetLatestVersion(),
		ForceUpdate:   in.GetForceUpdate(),
		DownloadUrl:   in.GetDownloadUrl(),
		Announcement:  in.GetAnnouncement(),
	}
}

// ListFeatureFlags 返回全部功能开关配置快照；可见性判定在网关按 Region/白名单/百分比完成。
func (s *Service) ListFeatureFlags(_ context.Context, _ *configv1.ListFeatureFlagsRequest) (*configv1.ListFeatureFlagsReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.FeatureFlagInfo, len(s.featureFlags))
	for i, f := range s.featureFlags {
		// 深拷贝 Region 与白名单切片，防止调用方修改缓存内部数据。
		out[i] = &configv1.FeatureFlagInfo{
			Name:               f.GetName(),
			Enabled:            f.GetEnabled(),
			Regions:            append([]string(nil), f.GetRegions()...),
			WhitelistPlayerIds: append([]int64(nil), f.GetWhitelistPlayerIds()...),
			Percentage:         f.GetPercentage(),
			Description:        f.GetDescription(),
		}
	}
	return &configv1.ListFeatureFlagsReply{Flags: out}, nil
}

// loadAssistConfig 读取并校验助战配置最新版本；未发布时返回默认关闭配置。
//
// 与功能开关一样直接以 config_version 最新版本为当前生效值，
// 解析或数值校验失败会让 Load 失败并保留旧缓存，避免错误配置被战斗开局使用。
func (s *Service) loadAssistConfig(ctx context.Context) (*configv1.AssistConfigInfo, error) {
	rows, err := s.repo.ListLatestConfigVersions(ctx, model.ConfigTypeAssist)
	if err != nil {
		return nil, err
	}
	info := &configv1.AssistConfigInfo{}
	for _, row := range rows {
		if row.ConfigKey != "default" {
			continue
		}
		var p model.AssistConfigPayload
		if err := json.Unmarshal([]byte(row.ContentJSON), &p); err != nil {
			return nil, err
		}
		if p.MaxTowerLevel < 0 || p.MaxTowerLevel > 1000 || p.DailyLimit < 0 || p.DailyLimit > 1000 {
			return nil, fmt.Errorf("invalid assist_config numbers")
		}
		info = &configv1.AssistConfigInfo{
			Enabled:         p.Enabled,
			AllowedStageIds: append([]int32(nil), p.AllowedStageIDs...),
			AllowedTowerIds: append([]int32(nil), p.AllowedTowerIDs...),
			MaxTowerLevel:   p.MaxTowerLevel,
			DailyLimit:      p.DailyLimit,
		}
	}
	return info, nil
}

// GetAssistConfig 返回助战配置副本；未配置或未启用时 enabled=false，调用方按无加成降级。
func (s *Service) GetAssistConfig(_ context.Context, _ *configv1.GetAssistConfigRequest) (*configv1.AssistConfigInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.assistCfg == nil {
		return &configv1.AssistConfigInfo{}, nil
	}
	return &configv1.AssistConfigInfo{
		Enabled:         s.assistCfg.GetEnabled(),
		AllowedStageIds: append([]int32(nil), s.assistCfg.GetAllowedStageIds()...),
		AllowedTowerIds: append([]int32(nil), s.assistCfg.GetAllowedTowerIds()...),
		MaxTowerLevel:   s.assistCfg.GetMaxTowerLevel(),
		DailyLimit:      s.assistCfg.GetDailyLimit(),
	}, nil
}
