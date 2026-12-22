// Package service 实现 config 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"sync"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	"ngame/internal/config/repo"
)

// Service 实现 config.v1.Config 服务。
//
// 配置读多写少，启动时全量加载到本地只读缓存，RPC 调用不访问数据库。
// 同时加载历史版本快照，支持 battle 按开局版本精确回放。
type Service struct {
	configv1.UnimplementedConfigServer

	repo   *repo.Repository
	logger *zap.Logger

	mu         sync.RWMutex
	stages     map[int32]cachedStage
	history    map[int32]map[int32]cachedStage
	maxVersion int32
}

type cachedStage struct {
	Version    int32
	ConfigJSON string
}

// New 构造 config 服务。
func New(r *repo.Repository, logger *zap.Logger) *Service {
	return &Service{
		repo:    r,
		logger:  logger,
		stages:  map[int32]cachedStage{},
		history: map[int32]map[int32]cachedStage{},
	}
}

// Load 从数据库加载全部配置与历史版本到内存缓存。需在对外提供服务前调用。
func (s *Service) Load(ctx context.Context) error {
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return err
	}
	versions, err := s.repo.ListVersions(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	s.logger.Info("config loaded",
		zap.Int("stages", len(rows)),
		zap.Int("versions", len(versions)),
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
