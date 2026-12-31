// Package service 实现 battle 服务的业务逻辑与 gRPC 接口。
//
// 核心流程：
//   - Start：从 config 服务取最新关卡配置，生成 seed 与 battleID，写入 Redis 战斗态（只存配置版本）；
//   - Settle：按开局锁定的配置版本取历史配置，校验归属/时间/操作序列，
//     按校验模式（full/sample/rule）决定重放比对或规则校验；
//     通过后写入 outbox 事件（异步发奖、更新进度与排行），失败则记录风控事件；
//   - GetBattle：查询战斗状态；
//   - ListRiskEvents：管理端查询风控事件。
package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	"ngame/engine"
	"ngame/internal/battle/model"
	"ngame/internal/battle/repo"
	"ngame/internal/battle/state"
	"ngame/internal/battle/verify"
	"ngame/pkg/broker"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/idgen"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
	"ngame/pkg/outbox"
	"ngame/pkg/risk"
)

// Service 实现 battle.v1.Battle 服务。
type Service struct {
	battlev1.UnimplementedBattleServer

	store     *state.Store
	repo      *repo.Repository
	configCli configv1.ConfigClient
	player    playerv1.PlayerClient
	inventory inventoryv1.InventoryClient
	mq        broker.Broker
	outbox    *outbox.Store
	ids       *idgen.Snowflake
	cfg       config.BattleConfig
	dynamic   *verify.Dynamic
	logger    *zap.Logger
	// cfgCache 缓存关卡配置（按 stageID+version），避免每场战斗都调用 config 服务。
	cfgCache *cache.Local
	// growthCache 缓存防御塔成长配置；变化频率极低，本地缓存减少开局/结算 RPC。
	growthCache *cache.Local
	// socialCli 用于解析助战；可为空，为空或调用失败时按无助战加成降级。
	socialCli socialv1.SocialClient
}

// SetSocialClient 注入社交服务客户端。
//
// 使用可选 setter 而非改动 New 参数列表，兼容现有单测与未部署 social 的部署形态；
// social 非核心依赖，调用失败时 Start 按无加成降级，不阻断正常开局。
func (s *Service) SetSocialClient(cli socialv1.SocialClient) {
	s.socialCli = cli
}

// New 构造 battle 服务。
func New(
	store *state.Store,
	r *repo.Repository,
	configCli configv1.ConfigClient,
	playerCli playerv1.PlayerClient,
	inventoryCli inventoryv1.InventoryClient,
	mq broker.Broker,
	outboxStore *outbox.Store,
	ids *idgen.Snowflake,
	cfg config.BattleConfig,
	logger *zap.Logger,
) *Service {
	svc := &Service{
		store:     store,
		repo:      r,
		configCli: configCli,
		player:    playerCli,
		inventory: inventoryCli,
		mq:        mq,
		outbox:    outboxStore,
		ids:       ids,
		cfg:       cfg,
		logger:    logger,
	}
	if store != nil {
		// 动态校验策略支持线上热切换，Redis 不可用时自动回退静态配置
		svc.dynamic = verify.NewDynamic(store.RDB(), cfg.DynamicKey)
	}
	ttl := time.Duration(cfg.ConfigCacheSeconds) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	svc.cfgCache = cache.NewLocal(4096, ttl)
	svc.growthCache = cache.NewLocal(16, 5*time.Minute)
	return svc
}

// Start 开局：校验关卡解锁、按玩家塔等级生成有效配置、锁定版本快照并生成战斗态。
//
// 有效配置 = 基础关卡配置 + 塔等级成长。服务端把同一份有效配置返回给客户端，
// 并在战斗态保存塔等级快照，结算时按 base 版本 + 快照重建，保证双端重放一致。
func (s *Service) Start(ctx context.Context, req *battlev1.StartRequest) (*battlev1.StartReply, error) {
	if req.GetPlayerId() <= 0 || req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and stage_id required")
	}

	// 解锁校验：strict_unlock=false 时 player 服务异常降级放行，避免进度服务抖动阻断玩法。
	unlocked, unlockErr := s.checkUnlock(ctx, req.GetPlayerId(), req.GetStageId())
	if unlockErr != nil {
		metrics.BattleUnlockChecksTotal.WithLabelValues("degraded").Inc()
		s.logger.Warn("stage unlock check failed",
			zap.Int64("player_id", req.GetPlayerId()),
			zap.Int32("stage_id", req.GetStageId()),
			zap.Bool("strict_unlock", s.cfg.StrictUnlock),
			zap.Error(unlockErr))
		if s.cfg.StrictUnlock {
			return nil, status.Error(codes.Unavailable, "unlock check unavailable")
		}
	} else if !unlocked {
		metrics.BattleUnlockChecksTotal.WithLabelValues("locked").Inc()
		return nil, status.Error(codes.FailedPrecondition, "stage locked")
	} else {
		metrics.BattleUnlockChecksTotal.WithLabelValues("ok").Inc()
	}

	stage, err := s.getStageConfig(ctx, req.GetStageId(), 0)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
			return nil, status.Error(codes.NotFound, "stage not found")
		}
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}

	// 开局即校验配置合法性，避免非法配置流入战斗态
	var base engine.Config
	if err := json.Unmarshal([]byte(stage.GetConfigJson()), &base); err != nil {
		return nil, status.Error(codes.Internal, "invalid stage config")
	}
	if err := base.Validate(); err != nil {
		return nil, status.Error(codes.Internal, "invalid stage config")
	}

	towerLevels := s.loadTowerLevels(ctx, req.GetPlayerId())
	// 助战解析：显式请求助战时校验配置/关系/次数并合并借用塔等级；
	// social 依赖异常时按无加成降级，业务规则拒绝则直接返回失败原因。
	assistSource := ""
	assistPlayerID := int64(0)
	if req.GetAssistPlayerId() > 0 {
		if s.socialCli == nil {
			metrics.BattleUnlockChecksTotal.WithLabelValues("assist_unavailable").Inc()
			s.logger.Warn("assist requested but social client unavailable, fallback to no bonus",
				zap.Int64("player_id", req.GetPlayerId()),
				zap.Int64("assist_player_id", req.GetAssistPlayerId()))
		} else {
			assistCtx, assistCancel := context.WithTimeout(ctx, 2*time.Second)
			assist, err := s.socialCli.ResolveAssist(assistCtx, &socialv1.ResolveAssistRequest{
				PlayerId: req.GetPlayerId(), OwnerPlayerId: req.GetAssistPlayerId(), StageId: req.GetStageId(),
			})
			assistCancel()
			if err != nil {
				if st, ok := status.FromError(err); ok && st.Code() == codes.Unavailable {
					s.logger.Warn("resolve assist degraded, fallback to no bonus",
						zap.Int64("player_id", req.GetPlayerId()),
						zap.Int64("assist_player_id", req.GetAssistPlayerId()), zap.Error(err))
				} else {
					s.logger.Warn("resolve assist failed, fallback to no bonus",
						zap.Int64("player_id", req.GetPlayerId()),
						zap.Int64("assist_player_id", req.GetAssistPlayerId()), zap.Error(err))
				}
			} else if !assist.GetAllowed() {
				reason := assist.GetReason()
				if reason == "" {
					reason = "assist rejected"
				}
				return nil, status.Error(codes.FailedPrecondition, reason)
			} else {
				assistSource = assist.GetSource()
				assistPlayerID = assist.GetOwnerPlayerId()
				if assistPlayerID <= 0 {
					assistPlayerID = req.GetAssistPlayerId()
				}
				if towerLevels == nil {
					towerLevels = make(map[int32]int32, len(assist.GetTowerLevels()))
				}
				for towerID, lv := range assist.GetTowerLevels() {
					if towerID > 0 && lv > 0 && lv > towerLevels[towerID] {
						towerLevels[towerID] = lv
					}
				}
			}
		}
	}
	engineVersion := engine.NormalizeEngineVersion(base.EngineVersion)
	base.EngineVersion = engineVersion
	effective := s.buildEffectiveConfig(ctx, base, towerLevels)
	effective.EngineVersion = engineVersion
	if err := effective.Validate(); err != nil {
		s.logger.Error("invalid effective stage config",
			zap.Int32("stage_id", req.GetStageId()), zap.Error(err))
		return nil, status.Error(codes.Internal, "invalid effective stage config")
	}
	effectiveJSON, err := json.Marshal(effective)
	if err != nil {
		return nil, status.Error(codes.Internal, "marshal effective config failed")
	}

	seed, err := randomSeed()
	if err != nil {
		return nil, status.Error(codes.Internal, "generate seed failed")
	}
	battleID := strconv.FormatInt(s.ids.Next(), 10)
	ttl := s.battleTTL()

	st := &state.BattleState{
		BattleID:          battleID,
		PlayerID:          req.GetPlayerId(),
		StageID:           req.GetStageId(),
		Seed:              seed,
		ConfigVersion:     stage.GetVersion(),
		EngineVersion:     engineVersion,
		BaseConfigVersion: stage.GetVersion(),
		TowerLevels:       towerLevels,
		AssistPlayerID:    assistPlayerID,
		AssistSource:      assistSource,
		BossID:            req.GetBossId(),
		ChallengeID:       req.GetChallengeId(),
		Status:            state.StatusPending,
		StartAt:           time.Now().Unix(),
	}
	if err := s.store.Save(ctx, st, ttl); err != nil {
		s.logger.Error("save battle state", zap.Error(err))
		return nil, status.Error(codes.Internal, "save battle state failed")
	}

	return &battlev1.StartReply{
		BattleId:      battleID,
		Seed:          seed,
		ConfigVersion: stage.GetVersion(),
		ConfigJson:    string(effectiveJSON),
		EngineVersion: engineVersion,
	}, nil
}

// StartArena 为竞技场挑战锁定服务端生成的 seed 与有效配置并创建战斗态。
//
// 与普通 Start 不同：不校验普通关卡解锁、不读取关卡配置版本，配置由 arena 服务
// 校验防守阵容与塔等级后生成并完整存入战斗态；结算时必须强制完整重放。
func (s *Service) StartArena(ctx context.Context, req *battlev1.StartArenaRequest) (*battlev1.StartReply, error) {
	if req.GetPlayerId() <= 0 || req.GetArenaChallengeId() <= 0 || req.GetConfigJson() == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, arena_challenge_id and config_json required")
	}
	var ec engine.Config
	if err := json.Unmarshal([]byte(req.GetConfigJson()), &ec); err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid arena config")
	}
	if normalizeMode(ec.Mode) != engine.ModeArena {
		return nil, status.Error(codes.InvalidArgument, "config mode must be arena")
	}
	engineVersion := engine.NormalizeEngineVersion(ec.EngineVersion)
	ec.EngineVersion = engineVersion
	if err := ec.Validate(); err != nil {
		s.logger.Warn("invalid arena config", zap.Error(err))
		return nil, status.Error(codes.InvalidArgument, "invalid arena config")
	}
	configJSON, err := json.Marshal(ec)
	if err != nil {
		return nil, status.Error(codes.Internal, "marshal arena config failed")
	}
	battleID := strconv.FormatInt(s.ids.Next(), 10)
	st := &state.BattleState{
		BattleID:         battleID,
		PlayerID:         req.GetPlayerId(),
		StageID:          0,
		Seed:             req.GetSeed(),
		ConfigVersion:    req.GetConfigVersion(),
		EngineVersion:    engineVersion,
		ArenaChallengeID: req.GetArenaChallengeId(),
		DefenderID:       req.GetDefenderId(),
		ArenaConfigJSON:  string(configJSON),
		Status:           state.StatusPending,
		StartAt:          time.Now().Unix(),
	}
	if err := s.store.Save(ctx, st, s.battleTTL()); err != nil {
		s.logger.Error("save arena battle state", zap.Error(err))
		return nil, status.Error(codes.Internal, "save battle state failed")
	}
	return &battlev1.StartReply{
		BattleId:      battleID,
		Seed:          req.GetSeed(),
		ConfigVersion: req.GetConfigVersion(),
		ConfigJson:    string(configJSON),
		EngineVersion: engineVersion,
	}, nil
}

// normalizeMode 归一化模式字符串，避免空值与大小写差异影响竞技场判断。
func normalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case engine.ModeArena:
		return engine.ModeArena
	case engine.ModeEndless:
		return engine.ModeEndless
	case engine.ModeChallenge:
		return engine.ModeChallenge
	default:
		return engine.ModeNormal
	}
}

// checkUnlock 调用 player 服务校验关卡是否解锁。
// player 客户端为空（单测场景）时直接放行；调用失败由 Start 按 strict_unlock 决定是否降级。
func (s *Service) checkUnlock(ctx context.Context, playerID int64, stageID int32) (bool, error) {
	if s.player == nil {
		return true, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.player.CheckStageUnlock(callCtx, &playerv1.CheckStageUnlockRequest{
		PlayerId: playerID,
		StageId:  stageID,
	})
	if err != nil {
		return false, err
	}
	return reply.GetUnlocked(), nil
}

// loadTowerLevels 读取玩家已解锁防御塔等级；inventory 异常时降级为全 1 级，
// 仅影响本局成长加成，不阻断开局。
func (s *Service) loadTowerLevels(ctx context.Context, playerID int64) map[int32]int32 {
	if s.inventory == nil {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.inventory.GetTowers(callCtx, &inventoryv1.GetTowersRequest{PlayerId: playerID})
	if err != nil {
		s.logger.Warn("load player towers failed, fallback to base config",
			zap.Int64("player_id", playerID), zap.Error(err))
		return nil
	}
	levels := make(map[int32]int32, len(reply.GetTowers()))
	for _, t := range reply.GetTowers() {
		if t.GetTowerId() > 0 && t.GetLevel() > 0 {
			levels[t.GetTowerId()] = t.GetLevel()
		}
	}
	return levels
}

// buildEffectiveConfig 按塔等级与成长配置生成有效关卡配置。
// 成长配置读取失败时保持基础配置不变，避免结算/开局出现不一致。
func (s *Service) buildEffectiveConfig(ctx context.Context, base engine.Config, levels map[int32]int32) engine.Config {
	if len(levels) == 0 {
		return base
	}
	growths, err := s.loadTowerGrowths(ctx)
	if err != nil {
		s.logger.Warn("load tower growth config failed, keep base config", zap.Error(err))
		return base
	}
	return engine.ApplyTowerLevels(base, growths, levels)
}

// loadTowerGrowths 读取防御塔成长配置（本地缓存 5 分钟）。
func (s *Service) loadTowerGrowths(ctx context.Context) ([]engine.TowerGrowth, error) {
	if raw, ok := s.growthCache.Get("all"); ok {
		var cached []engine.TowerGrowth
		if err := json.Unmarshal(raw, &cached); err == nil {
			return cached, nil
		}
		s.growthCache.Delete("all")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.configCli.GetTowerLevels(callCtx, &configv1.GetTowerLevelsRequest{})
	if err != nil {
		return nil, err
	}
	growths := make([]engine.TowerGrowth, 0, len(reply.GetTowers()))
	for _, t := range reply.GetTowers() {
		growths = append(growths, engine.TowerGrowth{
			TowerID:                t.GetTowerId(),
			MaxLevel:               t.GetMaxLevel(),
			DamageGrowthBP:         t.GetDamageGrowthBp(),
			RangeGrowthBP:          t.GetRangeGrowthBp(),
			IntervalReductionTicks: t.GetIntervalReductionTicks(),
		})
	}
	if raw, err := json.Marshal(growths); err == nil {
		s.growthCache.Set("all", raw)
	}
	return growths, nil
}

// Settle 结算：按当前校验模式执行重放比对或规则校验。
func (s *Service) Settle(ctx context.Context, req *battlev1.SettleRequest) (*battlev1.SettleReply, error) {
	if req.GetBattleId() == "" || req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "battle_id and player_id required")
	}

	st, err := s.store.Get(ctx, req.GetBattleId())
	if err != nil {
		return nil, status.Error(codes.Internal, "load battle state failed")
	}
	if st == nil {
		return nil, status.Error(codes.NotFound, "battle not found")
	}
	if st.PlayerID != req.GetPlayerId() {
		return nil, status.Error(codes.PermissionDenied, "battle not owned by player")
	}

	// 同一场战斗的结算必须串行：防止重复领奖与状态竞争
	release, ok, err := lock.Acquire(ctx, s.store.RDB(), "lock:battle:"+st.BattleID, 10*time.Second)
	if err != nil {
		return nil, status.Error(codes.Internal, "acquire lock failed")
	}
	if !ok {
		return nil, status.Error(codes.Aborted, "battle is being settled")
	}
	defer release()

	// 锁内重读，避免使用过期快照
	st, err = s.store.Get(ctx, req.GetBattleId())
	if err != nil {
		return nil, status.Error(codes.Internal, "reload battle state failed")
	}
	if st == nil {
		return nil, status.Error(codes.NotFound, "battle not found")
	}
	if st.Status != state.StatusPending {
		// 重复结算属于典型异常行为，记录风控事件但不覆盖既有战斗记录
		metrics.BattleSettleTotal.WithLabelValues("duplicate", "rejected").Inc()
		s.recordRisk(ctx, st, risk.EventDuplicateSettle, risk.SeverityWarn, map[string]any{
			"status": st.Status,
		})
		return nil, status.Error(codes.FailedPrecondition, "battle already settled")
	}

	// 时间窗口：耗时过短（疑似伪造）或过长（已过期）都拒绝
	elapsed := time.Now().Unix() - st.StartAt
	minDur := int64(s.cfg.MinDurationSeconds)
	if minDur <= 0 {
		minDur = 1
	}
	maxDur := int64(s.cfg.MaxDurationSeconds)
	if maxDur <= 0 {
		maxDur = 24 * 3600
	}
	if elapsed < minDur || elapsed > maxDur {
		claimed := resultFromPB(req.GetClaimedResult())
		metrics.BattleSettleTotal.WithLabelValues("time_window", "rejected").Inc()
		return s.reject(ctx, st, nil, claimed, "time_window",
			risk.EventTimeWindow, risk.SeverityHigh, "time window violated",
			map[string]any{"elapsed_seconds": elapsed, "min": minDur, "max": maxDur})
	}

	isArena := st.ArenaChallengeID > 0
	var ec engine.Config
	var engineVersion int32
	if isArena {
		// 竞技场配置由 arena 服务在开局时锁定并完整存入战斗态，结算不得回查可热更新的关卡配置。
		if err := json.Unmarshal([]byte(st.ArenaConfigJSON), &ec); err != nil {
			return nil, status.Error(codes.Internal, "invalid arena battle config")
		}
		engineVersion, err = resolveEngineVersion(st.EngineVersion, ec.EngineVersion)
		if err != nil {
			return nil, status.Error(codes.Internal, "unsupported engine version")
		}
		ec.EngineVersion = engineVersion
		if err := ec.Validate(); err != nil {
			return nil, status.Error(codes.Internal, "invalid arena battle config")
		}
	} else {
		// 按开局锁定的基础版本 + 塔等级快照重建有效配置，避免配置热更新导致重放结果不一致
		baseVersion := st.BaseConfigVersion
		if baseVersion <= 0 {
			baseVersion = st.ConfigVersion
		}
		stage, err := s.getStageConfig(ctx, st.StageID, baseVersion)
		if err != nil {
			s.logger.Error("load stage config for settle",
				zap.Int32("stage_id", st.StageID),
				zap.Int32("version", baseVersion),
				zap.Error(err))
			return nil, status.Error(codes.Internal, "load battle config failed")
		}
		if err := json.Unmarshal([]byte(stage.GetConfigJson()), &ec); err != nil {
			return nil, status.Error(codes.Internal, "invalid battle config")
		}
		// 按战斗态快照锁定引擎规则版本：旧战斗态无该字段时回退到配置自身版本（零值=1）。
		engineVersion, err = resolveEngineVersion(st.EngineVersion, ec.EngineVersion)
		if err != nil {
			s.logger.Error("unsupported battle engine version",
				zap.String("battle_id", st.BattleID),
				zap.Int32("engine_version", st.EngineVersion),
				zap.Error(err))
			return nil, status.Error(codes.Internal, "unsupported engine version")
		}
		ec.EngineVersion = engineVersion
		ec = s.buildEffectiveConfig(ctx, ec, st.TowerLevels)
		if err := ec.Validate(); err != nil {
			s.logger.Error("invalid battle effective config",
				zap.String("battle_id", st.BattleID), zap.Error(err))
			return nil, status.Error(codes.Internal, "invalid battle config")
		}
	}

	actions := make([]engine.Action, 0, len(req.GetActions()))
	for _, a := range req.GetActions() {
		actions = append(actions, engine.Action{
			Tick:    a.GetTick(),
			Type:    a.GetType(),
			SlotID:  a.GetSlotId(),
			Param:   a.GetParam(),
			TargetX: a.GetTargetX(),
			TargetY: a.GetTargetY(),
		})
	}

	claimed := resultFromPB(req.GetClaimedResult())
	if err := engine.ValidateActions(actions, ec.MaxTick); err != nil {
		metrics.BattleSettleTotal.WithLabelValues("validate", "rejected").Inc()
		return s.reject(ctx, st, actions, claimed, "validate",
			risk.EventRuleReject, risk.SeverityHigh, err.Error(),
			map[string]any{"elapsed_seconds": elapsed})
	}

	mode, rate := s.resolveMode(ctx)
	decision := verify.Decide(mode, st.BattleID, rate)
	if isArena {
		// 竞技场涉及积分与排名，禁止抽样/规则校验降级，始终完整重放。
		mode = verify.ModeFull
		decision = verify.Decision{Mode: verify.ModeFull, Replay: true}
	}

	var actual engine.Result
	if decision.Replay {
		// 服务端权威结果：同 seed + 同配置 + 操作序列重放
		start := time.Now()
		actual = engine.Run(st.Seed, ec, actions)
		metrics.BattleVerifyDuration.Observe(time.Since(start).Seconds())
		if actual != claimed {
			s.logger.Warn("battle result mismatch",
				zap.String("battle_id", st.BattleID),
				zap.Int64("player_id", st.PlayerID),
				zap.String("mode", string(mode)),
				zap.Any("actual", actual),
				zap.Any("claimed", claimed),
			)
			metrics.BattleSettleTotal.WithLabelValues(string(mode), "rejected").Inc()
			return s.reject(ctx, st, actions, claimed, string(mode),
				risk.EventResultMismatch, risk.SeverityHigh, "result mismatch",
				map[string]any{"elapsed_seconds": elapsed, "actual": actual, "claimed": claimed})
		}
	} else {
		// 未重放：轻量规则校验，只拦截明显不可能的结果以降低 CPU 成本
		if err := verify.RuleCheck(ec, claimed, actions); err != nil {
			metrics.BattleSettleTotal.WithLabelValues(string(mode), "rejected").Inc()
			return s.reject(ctx, st, actions, claimed, string(mode),
				risk.EventRuleReject, risk.SeverityHigh, err.Error(),
				map[string]any{"elapsed_seconds": elapsed, "claimed": claimed})
		}
		actual = claimed
	}

	if err := s.store.SetStatus(ctx, st.BattleID, state.StatusSettled, 10*time.Minute); err != nil {
		return nil, status.Error(codes.Internal, "update battle state failed")
	}
	metrics.BattleSettleTotal.WithLabelValues(string(mode), "verified").Inc()
	s.saveRecord(ctx, st, actions, actual, true, string(mode))

	if isArena {
		// 竞技场走专用事件，不发布普通 battle.settled，避免触发关卡奖励/任务/普通榜单。
		s.publishArenaSettled(ctx, st, actual, true, "")
		return &battlev1.SettleReply{
			Verified:        true,
			Stars:           actual.Stars,
			DestroyedTowers: actual.DestroyedTowers,
			DefenseBaseHp:   actual.DefenseBaseHP,
			Won:             actual.Won,
		}, nil
	}

	// 奖励由结算结果派生；异步消费者负责实际入账
	evt := event.BattleSettled{
		EventID:     "battle:settled:" + st.BattleID,
		BattleID:    st.BattleID,
		PlayerID:    st.PlayerID,
		StageID:     st.StageID,
		Stars:       actual.Stars,
		Ticks:       actual.Ticks,
		Gold:        int64(actual.Stars) * 50,
		Exp:         int64(actual.Stars) * 20,
		Verified:    true,
		Won:         actual.Won,
		Killed:      actual.Killed,
		Mode:        ec.Mode,
		BossID:      st.BossID,
		ChallengeID: st.ChallengeID,
	}
	if evt.Mode == "" {
		evt.Mode = engine.ModeNormal
	}
	if !actual.Won {
		evt.Gold = 0
		evt.Exp = 0
	}
	s.publishSettled(ctx, evt)

	return &battlev1.SettleReply{Verified: true, Stars: actual.Stars}, nil
}

// publishArenaSettled 发布竞技场专用结算事件，由 arena 异步更新积分/战报/排行。
func (s *Service) publishArenaSettled(ctx context.Context, st *state.BattleState, actual engine.Result, verified bool, reason string) {
	evt := event.ArenaChallengeSettled{
		EventID:         "arena:challenge_settled:" + st.BattleID,
		ChallengeID:     st.ArenaChallengeID,
		BattleID:        st.BattleID,
		AttackerID:      st.PlayerID,
		DefenderID:      st.DefenderID,
		Verified:        verified,
		Reason:          reason,
		Won:             actual.Won,
		Stars:           actual.Stars,
		DestroyedTowers: actual.DestroyedTowers,
		DefenseBaseHP:   actual.DefenseBaseHP,
		Ticks:           actual.Ticks,
		Gold:            actual.Gold,
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		s.logger.Error("marshal arena.challenge_settled", zap.String("battle_id", st.BattleID), zap.Error(err))
		return
	}
	s.enqueueEvent(ctx, event.SubjectArenaChallengeSettled, strconv.FormatInt(evt.AttackerID, 10), payload)
}

// publishSettled 把结算事件写入 outbox，由后台 relay 至少一次投递。
//
// 如果 outbox 不可用（例如迁移未完成），退回同步发布，避免直接丢失奖励事件；
// 消费端均使用 battle_id 幂等，重复投递不会重复发奖。
func (s *Service) publishSettled(ctx context.Context, evt event.BattleSettled) {
	payload, err := json.Marshal(evt)
	if err != nil {
		s.logger.Error("marshal battle.settled", zap.String("battle_id", evt.BattleID), zap.Error(err))
		return
	}
	s.enqueueEvent(ctx, event.SubjectBattleSettled, strconv.FormatInt(evt.PlayerID, 10), payload)
}

// enqueueEvent 优先写入本地消息表，由 relay 至少一次投递到 broker；
// outbox 不可用或未启用时退回直接发布，避免事件完全丢失。
func (s *Service) enqueueEvent(ctx context.Context, subject, key string, payload []byte) {
	if s.outbox != nil {
		now := time.Now()
		oevt := &outbox.Event{
			ID:           s.ids.Next(),
			Subject:      subject,
			PartitionKey: key,
			Payload:      payload,
			Status:       outbox.StatusPending,
			CreatedAt:    now,
			NextRetryAt:  now,
		}
		if err := s.outbox.Add(ctx, oevt); err == nil {
			return
		} else {
			s.logger.Error("enqueue outbox", zap.String("subject", subject), zap.Error(err))
		}
	}
	if s.mq == nil {
		return
	}
	if err := s.mq.Publish(ctx, subject, key, payload); err != nil {
		s.logger.Error("publish event", zap.String("subject", subject), zap.Error(err))
	}
}

// getStageConfig 读取关卡配置：本地缓存 → config 服务。
// version=0 表示最新版本；version>0 表示锁定版本。
func (s *Service) getStageConfig(ctx context.Context, stageID, version int32) (*configv1.StageReply, error) {
	key := fmt.Sprintf("%d:%d", stageID, version)
	if raw, ok := s.cfgCache.Get(key); ok {
		var reply configv1.StageReply
		if err := json.Unmarshal(raw, &reply); err == nil {
			return &reply, nil
		}
		s.cfgCache.Delete(key)
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	reply, err := s.configCli.GetStage(callCtx, &configv1.GetStageRequest{
		StageId: stageID,
		Version: version,
	})
	if err != nil {
		return nil, err
	}
	if version > 0 && reply.GetVersion() != version {
		return nil, status.Error(codes.Internal, "config version mismatch")
	}
	if raw, err := json.Marshal(reply); err == nil {
		s.cfgCache.Set(key, raw)
	}
	return reply, nil
}

// resolveMode 解析本次结算采用的校验模式。
// 优先级：Redis 动态配置 > 静态配置；verify_enabled=false 时强制降级为规则校验。
func (s *Service) resolveMode(ctx context.Context) (verify.Mode, float64) {
	mode := verify.ParseMode(s.cfg.VerifyMode)
	if mode == "" {
		// 兼容旧配置：verify_enabled=true 时默认全量重放
		if s.cfg.VerifyEnabled {
			mode = verify.ModeFull
		} else {
			mode = verify.ModeRule
		}
	}
	if !s.cfg.VerifyEnabled {
		mode = verify.ModeRule
	}
	rate := s.cfg.SampleRate

	if s.dynamic != nil {
		if dyn, ok := s.dynamic.Get(ctx); ok {
			if m := verify.ParseMode(dyn.Mode); m != "" {
				mode = m
			}
			if dyn.SampleRate != nil {
				rate = *dyn.SampleRate
			}
		}
	}
	if !s.cfg.VerifyEnabled {
		mode = verify.ModeRule
	}
	return mode, rate
}

// GetBattle 查询战斗状态。
func (s *Service) GetBattle(ctx context.Context, req *battlev1.GetBattleRequest) (*battlev1.GetBattleReply, error) {
	if req.GetBattleId() == "" {
		return nil, status.Error(codes.InvalidArgument, "battle_id required")
	}
	st, err := s.store.Get(ctx, req.GetBattleId())
	if err != nil {
		return nil, status.Error(codes.Internal, "load battle state failed")
	}
	if st == nil {
		return nil, status.Error(codes.NotFound, "battle not found")
	}
	return &battlev1.GetBattleReply{Status: st.Status}, nil
}

// ListRiskEvents 查询风控事件，按时间倒序。
func (s *Service) ListRiskEvents(ctx context.Context, req *battlev1.ListRiskEventsRequest) (*battlev1.ListRiskEventsReply, error) {
	list, err := s.repo.ListRiskEvents(ctx, req.GetPlayerId(), int(req.GetLimit()))
	if err != nil {
		s.logger.Error("list risk events", zap.Error(err))
		return nil, status.Error(codes.Internal, "list risk events failed")
	}
	out := make([]*battlev1.RiskEventInfo, 0, len(list))
	for _, e := range list {
		out = append(out, &battlev1.RiskEventInfo{
			Id:        e.ID,
			EventType: e.EventType,
			PlayerId:  e.PlayerID,
			BattleId:  e.BattleID,
			Severity:  e.Severity,
			Detail:    e.Detail,
			CreatedAt: e.CreatedAt.Unix(),
		})
	}
	return &battlev1.ListRiskEventsReply{Events: out}, nil
}

// reject 将战斗标记为拒绝、留痕并记录风控事件，返回 verified=false 的结算响应。
func (s *Service) reject(
	ctx context.Context,
	st *state.BattleState,
	actions []engine.Action,
	claimed engine.Result,
	mode, eventType, severity, reason string,
	extra map[string]any,
) (*battlev1.SettleReply, error) {
	_ = s.store.SetStatus(ctx, st.BattleID, state.StatusRejected, 10*time.Minute)
	s.saveRecord(ctx, st, actions, claimed, false, mode)

	detail := map[string]any{"reason": reason, "mode": mode}
	for k, v := range extra {
		detail[k] = v
	}
	s.recordRisk(ctx, st, eventType, severity, detail)
	if st.ArenaChallengeID > 0 {
		// 校验拒绝同样通知 arena 收敛挑战状态（不计积分、不退款），避免挑战永久 pending。
		s.publishArenaSettled(ctx, st, engine.Result{}, false, reason)
	}
	return &battlev1.SettleReply{Verified: false, Reason: reason}, nil
}

// recordRisk 落库风控事件并发布 NATS 告警。
// 写库/发布失败只记录日志，不能阻断结算响应或覆盖原始校验结论。
func (s *Service) recordRisk(ctx context.Context, st *state.BattleState, eventType, severity string, detail map[string]any) {
	metrics.RiskEventsTotal.WithLabelValues(eventType).Inc()

	dj, _ := json.Marshal(detail)
	evt := &model.RiskEvent{
		ID:        s.ids.Next(),
		EventType: eventType,
		PlayerID:  st.PlayerID,
		BattleID:  st.BattleID,
		Severity:  severity,
		Detail:    string(dj),
		CreatedAt: time.Now(),
	}
	if err := s.repo.CreateRiskEvent(ctx, evt); err != nil {
		s.logger.Error("save risk event",
			zap.String("battle_id", st.BattleID),
			zap.String("event_type", eventType),
			zap.Error(err),
		)
		// 即使落库失败也继续尝试发告警，避免风控信号完全丢失
	}
	s.logger.Warn("risk event",
		zap.String("event_type", eventType),
		zap.String("severity", severity),
		zap.Int64("player_id", st.PlayerID),
		zap.String("battle_id", st.BattleID),
	)
	payload, _ := json.Marshal(event.RiskEvent{
		ID:        evt.ID,
		EventType: eventType,
		PlayerID:  st.PlayerID,
		BattleID:  st.BattleID,
		Severity:  severity,
		Detail:    string(dj),
		CreatedAt: evt.CreatedAt.Unix(),
	})
	s.enqueueEvent(ctx, event.SubjectRiskEvent, strconv.FormatInt(st.PlayerID, 10), payload)
}

// saveRecord 同步落库战斗记录。写库失败只记录日志，不阻断结算主流程。
func (s *Service) saveRecord(ctx context.Context, st *state.BattleState, actions []engine.Action, result engine.Result, verified bool, mode string) {
	aj, _ := json.Marshal(actions)
	rj, _ := json.Marshal(result)
	now := time.Now()
	rec := &model.BattleRecord{
		ID:            s.ids.Next(),
		BattleID:      st.BattleID,
		PlayerID:      st.PlayerID,
		StageID:       st.StageID,
		EngineVersion: engine.NormalizeEngineVersion(st.EngineVersion),
		Seed:          st.Seed,
		ActionsJSON:   string(aj),
		ResultJSON:    string(rj),
		Verified:      verified,
		VerifyMode:    mode,
		CreatedAt:     now,
	}
	if err := s.repo.Create(ctx, rec); err != nil {
		s.logger.Error("save battle record", zap.String("battle_id", st.BattleID), zap.Error(err))
	}
	// 同步发布 battle.recorded 给 analytics 写入 ClickHouse；走 outbox/broker 异步链路，
	// 分析库不可用不会阻塞结算主流程。
	recorded, err := json.Marshal(event.BattleRecorded{
		ID:          rec.ID,
		BattleID:    rec.BattleID,
		PlayerID:    rec.PlayerID,
		StageID:     rec.StageID,
		Seed:        rec.Seed,
		ActionsJSON: rec.ActionsJSON,
		ResultJSON:  rec.ResultJSON,
		Verified:    rec.Verified,
		VerifyMode:  rec.VerifyMode,
		CreatedAt:   rec.CreatedAt.Unix(),
	})
	if err != nil {
		s.logger.Error("marshal battle.recorded", zap.String("battle_id", st.BattleID), zap.Error(err))
		return
	}
	s.enqueueEvent(ctx, event.SubjectBattleRecorded, strconv.FormatInt(st.PlayerID, 10), recorded)
}

// resolveEngineVersion 确定本场结算使用的引擎规则版本。
//
// 开局战斗态保存的 EngineVersion 优先，保证配置后续升级规则版本也不影响在途战斗；
// 阶段一遗留战斗态没有该字段（<=0）时回退到基础配置自身版本（零值按 1）。
// 超过当前引擎支持版本时返回错误，由调用方拒绝结算而非用新规则误重放。
func resolveEngineVersion(stateVersion, configVersion int32) (int32, error) {
	v := stateVersion
	if v <= 0 {
		v = engine.NormalizeEngineVersion(configVersion)
	}
	if v > engine.CurrentEngineVersion {
		return 0, fmt.Errorf("unsupported engine version %d (max %d)", v, engine.CurrentEngineVersion)
	}
	return v, nil
}

func (s *Service) battleTTL() time.Duration {
	if s.cfg.BattleTTLSeconds <= 0 {
		return 2 * time.Hour
	}
	return time.Duration(s.cfg.BattleTTLSeconds) * time.Second
}

func randomSeed() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func resultFromPB(r *battlev1.Result) engine.Result {
	if r == nil {
		return engine.Result{}
	}
	return engine.Result{
		Won:             r.GetWon(),
		Stars:           r.GetStars(),
		Killed:          r.GetKilled(),
		Leaked:          r.GetLeaked(),
		BaseHP:          r.GetBaseHp(),
		Ticks:           r.GetTicks(),
		Gold:            r.GetGold(),
		DestroyedTowers: r.GetDestroyedTowers(),
		DefenseBaseHP:   r.GetDefenseBaseHp(),
	}
}
