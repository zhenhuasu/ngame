// Package service 实现 rank 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/rank/model"
	"ngame/internal/rank/repo"
	"ngame/internal/rank/store"
	"ngame/pkg/broker"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/idgen"
	"ngame/pkg/metrics"
)

// Backend 抽象 Redis 排行存储，便于单元测试注入内存假实现。
type Backend interface {
	UpsertScore(ctx context.Context, key string, playerID int64, score int32) error
	Top(ctx context.Context, key string, limit int) ([]store.Entry, error)
	Self(ctx context.Context, key string, playerID int64) (rank int32, score int32, err error)
	AddTotalStars(ctx context.Context, seasonID, playerID int64, stageID int32, stars, maxTotalStars int32) (total int32, exceeded bool, err error)
	AddBoard(ctx context.Context, seasonID int64, board string) error
	Boards(ctx context.Context, seasonID int64) ([]string, error)
}

// Service 实现 rank.v1.Rank 服务。
//
// 排行榜主体使用 Redis ZSet（score 越高排名越靠前）；赛季配置、结算发奖与
// 历史快照落 MySQL global keyspace。battle.settled 事件驱动的更新是幂等的：
// 同一玩家只保留更高分，结算任务通过分布式锁选主且可失败重试。
type Service struct {
	rankv1.UnimplementedRankServer

	repo      *repo.Repository
	backend   Backend
	rdb       redis.UniversalClient
	ids       *idgen.Snowflake
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	wallet    walletv1.WalletClient
	mq        broker.Broker
	cfg       config.RankConfig
	logger    *zap.Logger

	mu      sync.RWMutex
	seasons map[int64]*model.Season

	// settleMu 串行化后台结算轮次，并保护 lastSeasonRefresh；
	// 防止手动触发与周期任务同时刷新赛季缓存或重复执行同一轮。
	settleMu          sync.Mutex
	lastSeasonRefresh time.Time

	// now 允许单测注入固定时钟，验证当前赛季切换与到期结算；线上始终为 time.Now。
	now func() time.Time
}

// New 构造 rank 服务并补齐赛季写入上限与后台任务默认参数。
// rdb 为 nil 时跳过分布式锁（仅单测使用），线上必须传入与 Backend 相同的 Redis 客户端。
func New(
	r *repo.Repository,
	backend Backend,
	rdb redis.UniversalClient,
	ids *idgen.Snowflake,
	player playerv1.PlayerClient,
	inventory inventoryv1.InventoryClient,
	wallet walletv1.WalletClient,
	mq broker.Broker,
	cfg config.RankConfig,
	logger *zap.Logger,
) *Service {
	if ids == nil {
		ids = idgen.NewSnowflake(0)
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	if cfg.SettlementIntervalSeconds <= 0 {
		cfg.SettlementIntervalSeconds = 5
	}
	if cfg.SettlementLockTTLSeconds <= 0 {
		cfg.SettlementLockTTLSeconds = 30
	}
	if cfg.ConfigRefreshSeconds <= 0 {
		cfg.ConfigRefreshSeconds = 10
	}
	if cfg.MaxStarsPerStage <= 0 {
		cfg.MaxStarsPerStage = 3
	}
	if cfg.MaxStageScore <= 0 {
		cfg.MaxStageScore = 3_000_000
	}
	if cfg.MaxTotalStars <= 0 {
		cfg.MaxTotalStars = 1_000_000
	}
	return &Service{
		repo:      r,
		backend:   backend,
		rdb:       rdb,
		ids:       ids,
		player:    player,
		inventory: inventory,
		wallet:    wallet,
		mq:        mq,
		cfg:       cfg,
		logger:    logger,
		seasons:   map[int64]*model.Season{},
		now:       time.Now,
	}
}

// LoadSeasons 从 MySQL 全量加载赛季配置到本地只读缓存，服务启动与后台刷新共用。
func (s *Service) LoadSeasons(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	rows, err := s.repo.ListSeasons(ctx)
	if err != nil {
		return err
	}
	next := make(map[int64]*model.Season, len(rows))
	for i := range rows {
		row := rows[i]
		next[row.SeasonID] = &row
	}
	s.mu.Lock()
	s.seasons = next
	s.mu.Unlock()
	return nil
}

// getSeason 优先读本地缓存，未命中时回源 MySQL 并回填，兼容多实例新建赛季后的查询。
func (s *Service) getSeason(ctx context.Context, seasonID int64) (*model.Season, error) {
	s.mu.RLock()
	cached := s.seasons[seasonID]
	s.mu.RUnlock()
	if cached != nil {
		cp := *cached
		return &cp, nil
	}
	if s.repo == nil {
		return nil, nil
	}
	row, err := s.repo.GetSeason(ctx, seasonID)
	if err != nil || row == nil {
		return row, err
	}
	s.mu.Lock()
	s.seasons[row.SeasonID] = row
	s.mu.Unlock()
	cp := *row
	return &cp, nil
}

// currentSeason 返回当前生效的赛季；若多条配置同时生效，选择开始时间最新、ID 最大的，
// 使运营新建赛季后无需等待旧赛季配置下架即可生效。
func (s *Service) currentSeason(now time.Time) *model.Season {
	unix := now.Unix()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *model.Season
	for _, season := range s.seasons {
		if !season.IsActiveAt(unix) {
			continue
		}
		if best == nil || season.StartAt > best.StartAt ||
			(season.StartAt == best.StartAt && season.SeasonID > best.SeasonID) {
			best = season
		}
	}
	if best == nil {
		return nil
	}
	cp := *best
	return &cp
}

// UpdateScore 更新玩家在指定关卡的分数（只增不减）。
// season_id>0 时写入赛季关卡榜；0 保持旧 key 兼容，供内部旧调用方继续使用。
func (s *Service) UpdateScore(ctx context.Context, req *rankv1.UpdateScoreRequest) (*rankv1.UpdateScoreReply, error) {
	if req.GetStageId() <= 0 || req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id and player_id required")
	}
	score := req.GetScore()
	if score < 0 || score > int32(s.cfg.MaxStageScore) {
		return nil, status.Error(codes.InvalidArgument, "score out of range")
	}
	key := store.LegacyStageKey(req.GetStageId())
	if req.GetSeasonId() > 0 {
		season, err := s.getSeason(ctx, req.GetSeasonId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query season failed", err)
		}
		if season == nil {
			return nil, status.Error(codes.NotFound, "season not found")
		}
		if !season.AllowsStage(req.GetStageId()) {
			return nil, status.Error(codes.InvalidArgument, "stage out of season range")
		}
		key = store.SeasonStageKey(season.SeasonID, req.GetStageId())
		if err := s.backend.AddBoard(ctx, season.SeasonID, stageBoardID(req.GetStageId())); err != nil {
			metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
			return nil, errs.Internal(ctx, s.logger, "update rank board failed", err)
		}
	}
	if err := s.backend.UpsertScore(ctx, key, req.GetPlayerId(), score); err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "update score failed", err)
	}
	metrics.RankUpdatesTotal.WithLabelValues("ok").Inc()
	return &rankv1.UpdateScoreReply{Ok: true}, nil
}

// GetTop 返回指定关卡的前 N 名，并可选返回玩家自己的名次。
// season_id>0 精确查询该赛季；season_id=0 优先当前赛季，无赛季配置时回退旧单关榜。
func (s *Service) GetTop(ctx context.Context, req *rankv1.GetTopRequest) (*rankv1.GetTopReply, error) {
	if req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "stage_id required")
	}
	limit := normalizeLimit(req.GetLimit(), 10)
	var seasonID int64
	key := store.LegacyStageKey(req.GetStageId())
	if req.GetSeasonId() > 0 {
		season, err := s.getSeason(ctx, req.GetSeasonId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query season failed", err)
		}
		if season == nil {
			return nil, status.Error(codes.NotFound, "season not found")
		}
		seasonID = season.SeasonID
		key = store.SeasonStageKey(season.SeasonID, req.GetStageId())
	} else if season := s.currentSeason(s.now()); season != nil && season.AllowsStage(req.GetStageId()) {
		seasonID = season.SeasonID
		key = store.SeasonStageKey(season.SeasonID, req.GetStageId())
	}
	entries, err := s.backend.Top(ctx, key, limit)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query rank failed", err)
	}
	out := make([]*rankv1.RankEntry, 0, len(entries))
	for i, e := range entries {
		rank := e.Rank
		if rank <= 0 {
			rank = int32(i + 1)
		}
		out = append(out, &rankv1.RankEntry{PlayerId: e.PlayerID, Score: e.Score, Rank: rank})
	}
	reply := &rankv1.GetTopReply{Entries: out, SeasonId: seasonID}
	if req.GetPlayerId() > 0 {
		rank, score, err := s.backend.Self(ctx, key, req.GetPlayerId())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "query self rank failed", err)
		}
		reply.SelfPlayerId = req.GetPlayerId()
		reply.SelfRank = rank
		reply.SelfScore = score
	}
	return reply, nil
}

// HandleSettled 消费战斗结算事件，按当前赛季写入多维榜；无赛季配置时兼容写旧关卡榜。
//
// 只接受 verified=true 的事件；星级/tick 超出合法范围或分数超过上限时不写入榜单，
// 而是发布 rank_score_anomaly 风控事件并打点，返回 nil 避免毒消息无限重投。
func (s *Service) HandleSettled(ctx context.Context, evt event.BattleSettled) error {
	if !evt.Verified {
		metrics.RankUpdatesTotal.WithLabelValues("skipped").Inc()
		return nil
	}
	// 败局事件 Stars 通常为 0，属于正常战斗结果而非异常分数：
	// 直接跳过写榜，避免触发 rank_score_anomaly 风控告警噪声。
	if !evt.Won {
		metrics.RankUpdatesTotal.WithLabelValues("skipped").Inc()
		return nil
	}
	if evt.StageID <= 0 || evt.PlayerID <= 0 {
		metrics.RankUpdatesTotal.WithLabelValues("skipped").Inc()
		return nil
	}
	if evt.Stars <= 0 || int(evt.Stars) > s.cfg.MaxStarsPerStage || evt.Ticks < 0 {
		s.rejectAnomaly(ctx, evt, "invalid stars or ticks", map[string]any{
			"stars": evt.Stars, "ticks": evt.Ticks,
		})
		return nil
	}
	score64 := int64(evt.Stars)*1_000_000 - int64(evt.Ticks)
	if score64 <= 0 || score64 > int64(s.cfg.MaxStageScore) {
		s.rejectAnomaly(ctx, evt, "stage score out of range", map[string]any{
			"stars": evt.Stars, "ticks": evt.Ticks, "score": score64,
		})
		return nil
	}
	mode := normalizeMode(evt.Mode)
	if mode == "" {
		mode = "normal"
	}
	score := int32(score64)

	season := s.currentSeason(s.now())
	if season == nil {
		if err := s.backend.UpsertScore(ctx, store.LegacyStageKey(evt.StageID), evt.PlayerID, score); err != nil {
			metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
			return err
		}
		metrics.RankUpdatesTotal.WithLabelValues("ok").Inc()
		return nil
	}
	if !season.AllowsStage(evt.StageID) || !season.AllowsMode(mode) {
		metrics.RankUpdatesTotal.WithLabelValues("skipped").Inc()
		return nil
	}

	// 总星上限在 Lua 内原子校验：超限时不写入最佳星级 Hash，避免污染后导致后续正常通关永久被拒。
	total, exceeded, err := s.backend.AddTotalStars(ctx, season.SeasonID, evt.PlayerID, evt.StageID, evt.Stars, int32(s.cfg.MaxTotalStars))
	if err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return err
	}
	if exceeded {
		s.rejectAnomaly(ctx, evt, "total stars out of range", map[string]any{
			"stars": evt.Stars, "total_stars": total,
		})
		return nil
	}
	if err := s.backend.UpsertScore(ctx, store.SeasonStageKey(season.SeasonID, evt.StageID), evt.PlayerID, score); err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return err
	}
	if err := s.backend.AddBoard(ctx, season.SeasonID, stageBoardID(evt.StageID)); err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return err
	}
	if err := s.backend.UpsertScore(ctx, store.SeasonTotalStarsKey(season.SeasonID), evt.PlayerID, total); err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return err
	}
	if err := s.backend.AddBoard(ctx, season.SeasonID, model.BoardTotalStars); err != nil {
		metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
		return err
	}
	// 仅挑战/无尽模式写入模式榜，普通模式避免额外的 ZSet 写入与维度快照。
	if mode == "challenge" || mode == "endless" {
		if err := s.backend.UpsertScore(ctx, store.SeasonModeKey(season.SeasonID, mode), evt.PlayerID, score); err != nil {
			metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
			return err
		}
		if err := s.backend.AddBoard(ctx, season.SeasonID, modeBoardID(mode)); err != nil {
			metrics.RankUpdatesTotal.WithLabelValues("failed").Inc()
			return err
		}
	}
	metrics.RankUpdatesTotal.WithLabelValues("ok").Inc()
	s.logger.Debug("rank updated",
		zap.Int64("season_id", season.SeasonID),
		zap.Int32("stage_id", evt.StageID),
		zap.Int64("player_id", evt.PlayerID),
		zap.Int32("score", score),
		zap.String("mode", mode),
	)
	return nil
}

// rejectAnomaly 记录异常排名分数：打点、输出告警日志并发布 risk.event。
// 风控事件发布失败只记日志，不影响消费位点推进，避免异常消息阻塞整个赛季写入。
func (s *Service) rejectAnomaly(ctx context.Context, evt event.BattleSettled, reason string, detail map[string]any) {
	metrics.RankUpdatesTotal.WithLabelValues("rejected").Inc()
	metrics.RiskEventsTotal.WithLabelValues("rank_score_anomaly").Inc()
	if detail == nil {
		detail = map[string]any{}
	}
	detail["reason"] = reason
	detail["stage_id"] = evt.StageID
	detail["mode"] = evt.Mode
	payload, _ := json.Marshal(detail)
	riskEvt := event.RiskEvent{
		ID:        s.ids.Next(),
		EventType: "rank_score_anomaly",
		PlayerID:  evt.PlayerID,
		BattleID:  evt.BattleID,
		Severity:  "high",
		Detail:    string(payload),
		CreatedAt: s.now().Unix(),
	}
	s.logger.Warn("rank score anomaly",
		zap.String("reason", reason),
		zap.Int64("player_id", evt.PlayerID),
		zap.String("battle_id", evt.BattleID),
		zap.Any("detail", detail),
	)
	if s.mq == nil {
		return
	}
	data, err := json.Marshal(riskEvt)
	if err != nil {
		return
	}
	if err := s.mq.Publish(ctx, event.SubjectRiskEvent, strconv.FormatInt(evt.PlayerID, 10), data); err != nil {
		s.logger.Error("publish rank risk event", zap.Error(err))
	}
}

// normalizeLimit 统一分页大小：<=0 用默认值，超过 100 截断，避免大结果集拖垮 Redis/网关。
func normalizeLimit(limit, def int32) int {
	if limit <= 0 {
		return int(def)
	}
	if limit > 100 {
		return 100
	}
	return int(limit)
}

// normalizeMode 规范化模式标识，与 engine 的 normal/endless/challenge 约定一致。
func normalizeMode(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func stageBoardID(stageID int32) string {
	return "stage:" + strconv.Itoa(int(stageID))
}

func modeBoardID(mode string) string {
	return "mode:" + normalizeMode(mode)
}

// seasonInfo 将持久化模型转换为 proto 响应。
func seasonInfo(s *model.Season) *rankv1.SeasonInfo {
	if s == nil {
		return nil
	}
	return &rankv1.SeasonInfo{
		SeasonId:        s.SeasonID,
		Name:            s.Name,
		StartAt:         s.StartAt,
		EndAt:           s.EndAt,
		StageMin:        s.StageMin,
		StageMax:        s.StageMax,
		Modes:           s.ModeList(),
		RewardRulesJson: s.RewardRulesJSON,
		TopN:            s.TopN,
		Status:          s.Status,
		SettledAt:       s.SettledAt,
	}
}

// formatSeasonID 仅用于日志/错误信息格式化。
func formatSeasonID(id int64) string {
	return fmt.Sprintf("season:%d", id)
}
