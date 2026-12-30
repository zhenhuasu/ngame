package governance

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/pkg/metrics"
)

const (
	// featureFlagRedisKey 是功能开关列表的跨实例短缓存 key。
	featureFlagRedisKey = "config:feature_flags:v1"
)

// errConfigUnavailable 表示 config 客户端未注入或被判定为不可用。
var errConfigUnavailable = errors.New("config service unavailable")

// VisibleFlag 是返回给当前玩家的可见功能开关。
type VisibleFlag struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// flagData 是缓存与灰度计算使用的功能开关内部结构。
type flagData struct {
	Name               string   `json:"name"`
	Enabled            bool     `json:"enabled"`
	Regions            []string `json:"regions"`
	WhitelistPlayerIDs []int64  `json:"whitelist_player_ids"`
	Percentage         int32    `json:"percentage"`
	Description        string   `json:"description"`
}

// flagCacheEntry 是本地功能开关缓存条目，stale 读取可避免短时间抖动放大。
type flagCacheEntry struct {
	flags   []flagData
	expires time.Time
}

// VisibleFeatureFlags 计算当前玩家可见的功能开关列表。
//
// 判定顺序：enabled -> Region 匹配 -> 白名单命中 -> player_id 确定性百分比；
// 配置加载失败时返回空列表（默认关闭）并记录 degraded 指标，不阻断主链路。
func (g *Governor) VisibleFeatureFlags(ctx context.Context, region string, playerID int64) []VisibleFlag {
	out := make([]VisibleFlag, 0)
	if g == nil {
		return out
	}
	if g.config == nil {
		metrics.FeatureFlagChecksTotal.WithLabelValues("degraded").Inc()
		return out
	}
	flags, err := g.loadFeatureFlags(ctx)
	if err != nil {
		metrics.FeatureFlagChecksTotal.WithLabelValues("degraded").Inc()
		if g.logger != nil {
			g.logger.Warn("load feature flags failed, default closed", zap.Error(err))
		}
		return out
	}
	for _, flag := range flags {
		if flagVisible(flag, region, playerID) {
			metrics.FeatureFlagChecksTotal.WithLabelValues("enabled").Inc()
			out = append(out, VisibleFlag{Name: flag.Name, Description: flag.Description})
		} else {
			metrics.FeatureFlagChecksTotal.WithLabelValues("disabled").Inc()
		}
	}
	return out
}

// flagVisible 按开关启用状态、Region、白名单与确定性百分比判断单个开关可见性。
func flagVisible(flag flagData, region string, playerID int64) bool {
	if !flag.Enabled {
		return false
	}
	if len(flag.Regions) > 0 {
		if strings.TrimSpace(region) == "" {
			return false
		}
		matched := false
		for _, r := range flag.Regions {
			if strings.EqualFold(strings.TrimSpace(r), strings.TrimSpace(region)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, id := range flag.WhitelistPlayerIDs {
		if id == playerID {
			return true
		}
	}
	if flag.Percentage <= 0 {
		return false
	}
	if flag.Percentage >= 100 {
		return true
	}
	return flagBucket(flag.Name, playerID) < int(flag.Percentage)
}

// flagBucket 使用 sha256(name:player_id) 映射到 [0,100)，保证多实例、多次请求结果稳定。
func flagBucket(name string, playerID int64) int {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", name, playerID)))
	return int(binary.BigEndian.Uint64(sum[:8]) % 100)
}

// loadFeatureFlags 按本地缓存 → Redis 缓存 → config RPC 顺序加载功能开关配置。
//
// 缓存过期后若下游不可用直接返回错误，由调用方按“配置异常默认关闭”处理并打点，
// 不沿用过期缓存，保证开关配置损坏或下线时优先关闭功能而不是继续放量。
func (g *Governor) loadFeatureFlags(ctx context.Context) ([]flagData, error) {
	now := time.Now()
	g.flagMu.Lock()
	entry := g.flagCache
	if entry != nil && now.Before(entry.expires) {
		flags := entry.flags
		g.flagMu.Unlock()
		return flags, nil
	}
	g.flagMu.Unlock()

	if g.rdb != nil {
		raw, err := g.rdb.Get(ctx, featureFlagRedisKey).Bytes()
		if err == nil {
			var cached []flagData
			if uerr := json.Unmarshal(raw, &cached); uerr == nil {
				g.storeFeatureFlags(cached, now)
				return cached, nil
			}
		}
	}

	if g.config == nil {
		return nil, errConfigUnavailable
	}
	callCtx, cancel := rpcContext(ctx)
	defer cancel()
	reply, err := g.config.ListFeatureFlags(callCtx, &configv1.ListFeatureFlagsRequest{})
	if err != nil {
		return nil, err
	}
	flags := make([]flagData, 0, len(reply.GetFlags()))
	for _, f := range reply.GetFlags() {
		flags = append(flags, flagData{
			Name:               f.GetName(),
			Enabled:            f.GetEnabled(),
			Regions:            append([]string(nil), f.GetRegions()...),
			WhitelistPlayerIDs: append([]int64(nil), f.GetWhitelistPlayerIds()...),
			Percentage:         f.GetPercentage(),
			Description:        f.GetDescription(),
		})
	}
	g.storeFeatureFlags(flags, now)
	if g.rdb != nil {
		if raw, merr := json.Marshal(flags); merr == nil {
			if serr := g.rdb.Set(ctx, featureFlagRedisKey, raw, g.featureFlagCacheTTL()).Err(); serr != nil && g.logger != nil {
				g.logger.Debug("write feature flag redis cache failed", zap.Error(serr))
			}
		}
	}
	return flags, nil
}

// storeFeatureFlags 更新本地缓存并设置过期时间。
func (g *Governor) storeFeatureFlags(flags []flagData, now time.Time) {
	g.flagMu.Lock()
	g.flagCache = &flagCacheEntry{flags: flags, expires: now.Add(g.featureFlagCacheTTL())}
	g.flagMu.Unlock()
}

// FeatureEnabled 判断指定功能开关对当前玩家是否开启。
//
// 与 VisibleFeatureFlags 使用同一套 enabled/Region/白名单/百分比规则；
// 配置缺失、开关不存在或 config 异常时一律返回 false（默认关闭），
// 确保未配置或配置故障时社交功能不会被误放量。
func (g *Governor) FeatureEnabled(ctx context.Context, name, region string, playerID int64) bool {
	if g == nil || g.config == nil || name == "" {
		return false
	}
	flags, err := g.loadFeatureFlags(ctx)
	if err != nil {
		metrics.FeatureFlagChecksTotal.WithLabelValues("degraded").Inc()
		if g.logger != nil {
			g.logger.Warn("load feature flags failed, feature closed",
				zap.String("flag", name), zap.Error(err))
		}
		return false
	}
	for _, flag := range flags {
		if flag.Name != name {
			continue
		}
		if flagVisible(flag, region, playerID) {
			metrics.FeatureFlagChecksTotal.WithLabelValues("enabled").Inc()
			return true
		}
		metrics.FeatureFlagChecksTotal.WithLabelValues("disabled").Inc()
		return false
	}
	return false
}
