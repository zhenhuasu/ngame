// Package service 实现 config 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"sync"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/model"
	"ngame/internal/config/repo"
)

// Service 实现 config.v1.Config 服务。
//
// 配置读多写少，启动时全量加载到本地只读缓存，RPC 调用不访问数据库。
// 同时加载历史版本快照，支持 battle 按开局版本精确回放。
type Service struct {
	configv1.UnimplementedConfigServer
	configv1.UnimplementedConfigAdminServer

	repo   *repo.Repository
	logger *zap.Logger

	mu sync.RWMutex
	// lastReleaseID 记录最近一次已加载到的 config_release 最大 ID，用于多副本增量热刷新。
	lastReleaseID int64
	stages        map[int32]cachedStage
	history       map[int32]map[int32]cachedStage
	maxVersion    int32

	metas      []*configv1.StageInfo
	metaByID   map[int32]*configv1.StageInfo
	towerCfgs  []*configv1.TowerLevelConfigInfo
	products   []*configv1.ShopProductInfo
	itemConfig map[int32]*configv1.ItemConfigInfo

	// 阶段二留存配置：启动加载后只读，玩家侧高频查询直接命中进程内存。
	signinCfg    *configv1.SigninConfigInfo
	quests       []*configv1.QuestConfigInfo
	achievements []*configv1.AchievementConfigInfo
	guideSteps   []*configv1.GuideStepInfo

	// 阶段三批次 C：版本强更与功能开关配置，按平台/开关名从 config_version 最新版本加载。
	clientVersions map[string]*configv1.ClientVersionInfo
	featureFlags   []*configv1.FeatureFlagInfo
	// assistCfg 是助战玩法配置，未发布时默认关闭，避免运营未配置就放量。
	assistCfg *configv1.AssistConfigInfo
}

type cachedStage struct {
	Version    int32
	ConfigJSON string
}

// New 构造 config 服务。
func New(r *repo.Repository, logger *zap.Logger) *Service {
	return &Service{
		repo:       r,
		logger:     logger,
		stages:     map[int32]cachedStage{},
		history:    map[int32]map[int32]cachedStage{},
		metaByID:   map[int32]*configv1.StageInfo{},
		itemConfig: map[int32]*configv1.ItemConfigInfo{},

		clientVersions: map[string]*configv1.ClientVersionInfo{},
	}
}

// Load 从数据库加载全部配置、历史版本与运营配置到内存缓存。需在对外提供服务前调用。
func (s *Service) Load(ctx context.Context) error {
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return err
	}
	versions, err := s.repo.ListVersions(ctx)
	if err != nil {
		return err
	}
	metas, err := s.repo.ListStageMetas(ctx)
	if err != nil {
		return err
	}
	towers, err := s.repo.ListTowerLevels(ctx)
	if err != nil {
		return err
	}
	products, err := s.repo.ListShopProducts(ctx)
	if err != nil {
		return err
	}
	items, err := s.repo.ListItemConfigs(ctx)
	if err != nil {
		return err
	}
	releaseID, err := s.repo.MaxReleaseID(ctx)
	if err != nil {
		return err
	}
	signinCfg, err := s.repo.GetSigninConfig(ctx)
	if err != nil {
		return err
	}
	quests, err := s.repo.ListQuests(ctx)
	if err != nil {
		return err
	}
	achievements, err := s.repo.ListAchievements(ctx)
	if err != nil {
		return err
	}
	guides, err := s.repo.ListGuideConfigs(ctx)
	if err != nil {
		return err
	}
	// 在替换缓存前完成所有可能失败的校验，保证 Load 失败时旧缓存仍然可用。
	if err := validateRetentionConfig(quests, achievements); err != nil {
		return err
	}
	clientVersions, featureFlags, err := s.loadGovernanceConfig(ctx)
	if err != nil {
		return err
	}
	assistCfg, err := s.loadAssistConfig(ctx)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReleaseID = releaseID
	s.stages = make(map[int32]cachedStage, len(rows))
	s.history = make(map[int32]map[int32]cachedStage, len(rows))
	s.maxVersion = 0
	for _, row := range rows {
		s.stages[row.StageID] = cachedStage{Version: row.Version, ConfigJSON: row.ConfigJSON}
		if row.Version > s.maxVersion {
			s.maxVersion = row.Version
		}
	}
	for _, row := range versions {
		m := s.history[row.StageID]
		if m == nil {
			m = map[int32]cachedStage{}
			s.history[row.StageID] = m
		}
		m[row.Version] = cachedStage{Version: row.Version, ConfigJSON: row.ConfigJSON}
	}
	s.metas = make([]*configv1.StageInfo, 0, len(metas))
	s.metaByID = make(map[int32]*configv1.StageInfo, len(metas))
	for _, m := range metas {
		info := toStageInfo(m)
		s.metas = append(s.metas, info)
		s.metaByID[info.StageId] = info
	}
	s.towerCfgs = make([]*configv1.TowerLevelConfigInfo, 0, len(towers))
	for _, t := range towers {
		s.towerCfgs = append(s.towerCfgs, toTowerConfig(t))
	}
	s.products = make([]*configv1.ShopProductInfo, 0, len(products))
	for _, p := range products {
		s.products = append(s.products, toProductInfo(p))
	}
	s.itemConfig = make(map[int32]*configv1.ItemConfigInfo, len(items))
	for _, it := range items {
		s.itemConfig[it.ItemID] = &configv1.ItemConfigInfo{
			ItemId:      it.ItemID,
			Name:        it.Name,
			Description: it.Description,
			EffectJson:  it.EffectJSON,
			Enabled:     it.Enabled,
		}
	}
	if err := s.loadRetentionUnlocked(signinCfg, quests, achievements, guides); err != nil {
		return err
	}
	s.clientVersions = clientVersions
	s.featureFlags = featureFlags
	s.assistCfg = assistCfg
	s.logger.Info("config loaded",
		zap.Int("stages", len(rows)),
		zap.Int("versions", len(versions)),
		zap.Int("stage_metas", len(metas)),
		zap.Int("tower_levels", len(towers)),
		zap.Int("shop_products", len(products)),
		zap.Int("items", len(items)),
		zap.Int("quests", len(quests)),
		zap.Int("achievements", len(achievements)),
		zap.Int("guide_steps", len(guides)),
		zap.Int32("version", s.maxVersion))
	return nil
}

// GetStage 返回指定关卡配置与版本。
// version=0 返回最新版本；version>0 返回历史指定版本，供战斗重放锁定配置。
func (s *Service) GetStage(_ context.Context, req *configv1.GetStageRequest) (*configv1.StageReply, error) {
	if req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v := req.GetVersion(); v > 0 {
		if m := s.history[req.GetStageId()]; m != nil {
			if st, ok := m[v]; ok {
				return &configv1.StageReply{Version: st.Version, ConfigJson: st.ConfigJSON}, nil
			}
		}
		return nil, status.Error(codes.NotFound, "stage version not found")
	}
	st, ok := s.stages[req.GetStageId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "stage not found")
	}
	return &configv1.StageReply{Version: st.Version, ConfigJson: st.ConfigJSON}, nil
}

// GetVersion 返回当前配置总版本。
func (s *Service) GetVersion(_ context.Context, _ *configv1.GetVersionRequest) (*configv1.VersionReply, error) {
	s.mu.RLock()
	v := s.maxVersion
	s.mu.RUnlock()
	return &configv1.VersionReply{Version: v}, nil
}

// ListStages 返回按章节与关卡排序的目录元数据。
func (s *Service) ListStages(_ context.Context, _ *configv1.ListStagesRequest) (*configv1.ListStagesReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.StageInfo, len(s.metas))
	copy(out, s.metas)
	return &configv1.ListStagesReply{Stages: out}, nil
}

// GetStageMeta 返回单个关卡目录元数据。
func (s *Service) GetStageMeta(_ context.Context, req *configv1.GetStageMetaRequest) (*configv1.StageInfo, error) {
	if req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id required")
	}
	s.mu.RLock()
	info, ok := s.metaByID[req.GetStageId()]
	s.mu.RUnlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "stage meta not found")
	}
	return info, nil
}

// GetTowerLevels 返回防御塔局外升级配置。
func (s *Service) GetTowerLevels(_ context.Context, _ *configv1.GetTowerLevelsRequest) (*configv1.GetTowerLevelsReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.TowerLevelConfigInfo, len(s.towerCfgs))
	copy(out, s.towerCfgs)
	return &configv1.GetTowerLevelsReply{Towers: out}, nil
}

// GetShopProducts 返回虚拟商店商品配置。
func (s *Service) GetShopProducts(_ context.Context, _ *configv1.GetShopProductsRequest) (*configv1.GetShopProductsReply, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*configv1.ShopProductInfo, len(s.products))
	copy(out, s.products)
	return &configv1.GetShopProductsReply{Products: out}, nil
}

// GetItemConfig 返回道具使用效果配置。
func (s *Service) GetItemConfig(_ context.Context, req *configv1.GetItemConfigRequest) (*configv1.ItemConfigInfo, error) {
	if req.GetItemId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "item_id required")
	}
	s.mu.RLock()
	info, ok := s.itemConfig[req.GetItemId()]
	s.mu.RUnlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "item config not found")
	}
	return info, nil
}

func toStageInfo(m model.StageMeta) *configv1.StageInfo {
	return &configv1.StageInfo{
		StageId:              m.StageID,
		Name:                 m.Name,
		ChapterId:            m.ChapterID,
		ChapterName:          m.ChapterName,
		ChapterOrder:         m.ChapterOrder,
		StageOrder:           m.StageOrder,
		UnlockPrevStageId:    m.UnlockPrevStageID,
		UnlockPrevStars:      m.UnlockPrevStars,
		FirstClearRewardJson: m.FirstClearRewardJSON,
		StarRewardsJson:      m.StarRewardsJSON,
		Enabled:              m.Enabled,
	}
}

func toTowerConfig(t model.TowerLevelConfig) *configv1.TowerLevelConfigInfo {
	return &configv1.TowerLevelConfigInfo{
		TowerId:                t.TowerID,
		MaxLevel:               t.MaxLevel,
		UnlockCost:             t.UnlockCost,
		UnlockCurrency:         t.UnlockCurrency,
		UpgradeCostBase:        t.UpgradeCostBase,
		UpgradeCostStep:        t.UpgradeCostStep,
		UpgradeCurrency:        t.UpgradeCurrency,
		DamageGrowthBp:         t.DamageGrowthBP,
		RangeGrowthBp:          t.RangeGrowthBP,
		IntervalReductionTicks: t.IntervalReductionTicks,
	}
}

func toProductInfo(p model.ShopProduct) *configv1.ShopProductInfo {
	return &configv1.ShopProductInfo{
		ProductId:   p.ProductID,
		Name:        p.Name,
		Description: p.Description,
		Currency:    p.Currency,
		Price:       p.Price,
		RewardJson:  p.RewardJSON,
		LimitType:   p.LimitType,
		LimitCount:  p.LimitCount,
		StartAt:     p.StartAt,
		EndAt:       p.EndAt,
		SortOrder:   p.SortOrder,
		Enabled:     p.Enabled,
	}
}
