// Package service 实现 player 服务的业务逻辑与 gRPC 接口。
package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/internal/player/model"
	"ngame/internal/player/repo"
	"ngame/pkg/cache"
	"ngame/pkg/config"
	"ngame/pkg/event"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/metrics"
	"ngame/pkg/reward"
)

// Service 实现 player.v1.Player 服务。
//
// 金币与钻石权威数据在 wallet 账本，player 表只保留经验等资料字段；
// GetProfile 会把 wallet 金币/钻石余额叠加到返回值，资料本身通过本地 + Redis 两级缓存降低读压力。
type Service struct {
	playerv1.UnimplementedPlayerServer

	repo      *repo.Repository
	wallet    walletv1.WalletClient
	configCli configv1.ConfigClient
	inventory inventoryv1.InventoryClient
	logger    *zap.Logger

	profileCache   *cache.Loader
	retentionCache *cache.Loader
	// now 允许测试注入固定时钟，验证跨天/跨周周期切换；线上始终为 time.Now。
	now func() time.Time
}

// New 构造 player 服务。
// rdb 可为 nil（仅本地缓存）；wallet/config/inventory 可为 nil（单测或降级时回退到 player 表/本地逻辑）。
func New(
	r *repo.Repository,
	rdb redis.UniversalClient,
	walletCli walletv1.WalletClient,
	configCli configv1.ConfigClient,
	inventoryCli inventoryv1.InventoryClient,
	cacheCfg config.CacheConfig,
	logger *zap.Logger,
) *Service {
	profileTTL := time.Duration(cacheCfg.ProfileTTLSeconds) * time.Second
	if profileTTL <= 0 {
		profileTTL = 2 * time.Second
	}
	localTTL := time.Duration(cacheCfg.LocalTTLSeconds) * time.Second
	if localTTL <= 0 {
		localTTL = time.Second
	}
	local := cache.NewLocal(50000, localTTL)
	retentionLocal := cache.NewLocal(1024, localTTL)
	return &Service{
		repo:           r,
		wallet:         walletCli,
		configCli:      configCli,
		inventory:      inventoryCli,
		logger:         logger,
		profileCache:   cache.NewLoader(local, rdb, "player:profile:", profileTTL),
		retentionCache: cache.NewLoader(retentionLocal, rdb, "player:retention:", 30*time.Second),
		now:            time.Now,
	}
}

// GetProfile 查询玩家资料，不存在则懒创建默认资料。
func (s *Service) GetProfile(ctx context.Context, req *playerv1.GetProfileRequest) (*playerv1.PlayerProfile, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	playerID := req.GetPlayerId()
	var p *model.Player
	found, err := s.profileCache.GetOrLoadJSON(ctx, strconv.FormatInt(playerID, 10), &p,
		func(ctx context.Context) (any, bool, error) {
			player, err := s.ensurePlayer(ctx, playerID)
			if err != nil {
				return nil, false, err
			}
			return player, true, nil
		})
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query player failed", err)
	}
	if !found || p == nil {
		return nil, errs.Internal(ctx, s.logger, "query player failed",
			fmt.Errorf("player %d missing after ensure: found=%v p_nil=%v", playerID, found, p == nil))
	}

	// 金币/钻石展示以 wallet 账本为准；允许秒级最终一致，失败时回退到 player 表旧值，
	// 避免 wallet 短暂不可用导致资料接口整体不可用。
	var stamina int64
	if s.wallet != nil {
		if balance, err := s.fetchWalletBalance(ctx, playerID, "gold"); err == nil {
			p.Gold = balance
		} else {
			s.logger.Debug("query wallet gold failed, fallback to player table",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
		if balance, err := s.fetchWalletBalance(ctx, playerID, "diamond"); err == nil {
			p.Diamond = balance
		} else {
			s.logger.Debug("query wallet diamond failed, fallback to player table",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
		// 体力在 player 表没有旧值可回退，社交服务不可用/账本失败时返回 0，
		// 保证资料接口不因非核心资源降级而整体失败。
		if balance, err := s.fetchWalletBalance(ctx, playerID, "stamina"); err == nil {
			stamina = balance
		} else {
			s.logger.Debug("query wallet stamina failed, fallback to 0",
				zap.Int64("player_id", playerID), zap.Error(err))
		}
	}
	profile := toProfile(p)
	profile.Stamina = stamina
	return profile, nil
}

// fetchWalletBalance 以短超时查询 wallet 指定币种余额，避免 wallet 抖动拖慢资料接口。
func (s *Service) fetchWalletBalance(ctx context.Context, playerID int64, currency string) (int64, error) {
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	resp, err := s.wallet.GetBalance(callCtx, &walletv1.GetBalanceRequest{
		PlayerId: playerID, Currency: currency,
	})
	if err != nil {
		return 0, err
	}
	return resp.GetBalance(), nil
}

// AddReward 发放奖励并返回最新资料。
//
// 金币与钻石都通过 wallet 对应币种账本入账（biz_id 幂等），经验通过 reward_ledger 幂等；
// 三者使用同一 bizID 时，重复调用不会重复发放。
func (s *Service) AddReward(ctx context.Context, req *playerv1.AddRewardRequest) (*playerv1.PlayerProfile, error) {
	playerID := req.GetPlayerId()
	if playerID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	if req.GetGold() < 0 || req.GetDiamond() < 0 || req.GetExp() < 0 {
		return nil, status.Error(codes.InvalidArgument, "reward values must be non-negative")
	}
	if _, err := s.ensurePlayer(ctx, playerID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "ensure player failed", err)
	}

	bizID := req.GetBizId()
	if bizID == "" {
		// 无业务幂等键的直发奖励生成一次性流水号，避免阻塞正常发奖
		bizID = fmt.Sprintf("player_reward:%d:%d", playerID, time.Now().UnixNano())
	}
	gold, diamond := req.GetGold(), req.GetDiamond()
	if s.wallet != nil {
		if gold > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: gold, BizType: "player_reward", BizId: bizID, Currency: "gold",
			})
			cancel()
			if err != nil {
				s.logger.Error("credit wallet gold", zap.Int64("player_id", playerID), zap.Error(err))
				return nil, status.Error(codes.Unavailable, "credit gold failed")
			}
			gold = 0
		}
		if diamond > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: diamond, BizType: "player_reward", BizId: bizID, Currency: "diamond",
			})
			cancel()
			if err != nil {
				s.logger.Error("credit wallet diamond", zap.Int64("player_id", playerID), zap.Error(err))
				return nil, status.Error(codes.Unavailable, "credit diamond failed")
			}
			diamond = 0
		}
	}
	if _, err := s.repo.AddRewardIdempotent(ctx, playerID, gold, diamond, req.GetExp(), bizID); err != nil {
		return nil, errs.Internal(ctx, s.logger, "add reward failed", err)
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))
	return s.GetProfile(ctx, &playerv1.GetProfileRequest{PlayerId: playerID})
}

// UpdateProgress 更新关卡进度：只在新成绩更优时覆盖。
func (s *Service) UpdateProgress(ctx context.Context, req *playerv1.UpdateProgressRequest) (*playerv1.UpdateProgressReply, error) {
	if req.GetPlayerId() <= 0 || req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and stage_id required")
	}
	cur, err := s.repo.GetProgress(ctx, req.GetPlayerId(), req.GetStageId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query progress failed", err)
	}
	now := time.Now()
	if cur == nil {
		cur = &model.StageProgress{
			PlayerID:  req.GetPlayerId(),
			StageID:   req.GetStageId(),
			Stars:     req.GetStars(),
			BestTicks: req.GetTicks(),
			UpdatedAt: now,
		}
		if err := s.repo.CreateProgress(ctx, cur); err != nil {
			return nil, errs.Internal(ctx, s.logger, "create progress failed", err)
		}
		return &playerv1.UpdateProgressReply{Ok: true}, nil
	}
	// 更优判定：星级更高，或星级相同但用时更短（0 视为未通关）
	better := req.GetStars() > cur.Stars ||
		(req.GetStars() == cur.Stars && (cur.BestTicks == 0 || req.GetTicks() < cur.BestTicks))
	if better {
		cur.Stars = req.GetStars()
		cur.BestTicks = req.GetTicks()
		cur.UpdatedAt = now
		if err := s.repo.UpdateProgress(ctx, cur); err != nil {
			return nil, errs.Internal(ctx, s.logger, "update progress failed", err)
		}
	}
	return &playerv1.UpdateProgressReply{Ok: true}, nil
}

// GetProgress 返回玩家全部关卡进度与奖励领取记录。
func (s *Service) GetProgress(ctx context.Context, req *playerv1.GetProgressRequest) (*playerv1.GetProgressReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	rows, err := s.repo.ListProgress(ctx, req.GetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query progress failed", err)
	}
	claims, err := s.repo.ListRewardClaims(ctx, req.GetPlayerId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query reward claims failed", err)
	}
	out := &playerv1.GetProgressReply{
		Progresses: make([]*playerv1.StageProgressInfo, 0, len(rows)),
		Claims:     make([]*playerv1.StageRewardClaimInfo, 0, len(claims)),
	}
	for _, p := range rows {
		out.Progresses = append(out.Progresses, &playerv1.StageProgressInfo{
			StageId: p.StageID, Stars: p.Stars, BestTicks: p.BestTicks,
		})
	}
	for _, c := range claims {
		out.Claims = append(out.Claims, &playerv1.StageRewardClaimInfo{
			StageId: c.StageID, ClaimType: c.ClaimType,
		})
	}
	return out, nil
}

// CheckStageUnlock 校验关卡前置星级是否满足解锁条件。
func (s *Service) CheckStageUnlock(ctx context.Context, req *playerv1.CheckStageUnlockRequest) (*playerv1.CheckStageUnlockReply, error) {
	if req.GetPlayerId() <= 0 || req.GetStageId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and stage_id required")
	}
	meta, err := s.getStageMeta(ctx, req.GetStageId())
	if err != nil {
		return nil, err
	}
	if !meta.GetEnabled() {
		return &playerv1.CheckStageUnlockReply{Unlocked: false}, nil
	}
	reply := &playerv1.CheckStageUnlockReply{
		PrevStageId:   meta.GetUnlockPrevStageId(),
		RequiredStars: meta.GetUnlockPrevStars(),
	}
	if meta.GetUnlockPrevStageId() == 0 {
		reply.Unlocked = true
		return reply, nil
	}
	required := meta.GetUnlockPrevStars()
	if required <= 0 {
		required = 1
	}
	reply.RequiredStars = required
	prev, err := s.repo.GetProgress(ctx, req.GetPlayerId(), meta.GetUnlockPrevStageId())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query progress failed", err)
	}
	if prev != nil {
		reply.PrevStars = prev.Stars
		reply.Unlocked = prev.Stars >= required
	}
	return reply, nil
}

// ClaimStageReward 领取首通/星级奖励。
//
// 先写 stage_reward_claim 唯一记录占位，再以同一 biz_id 调用 wallet/inventory 幂等发放；
// 即使首次发放中途失败，玩家重试时仍会尝试补齐各步骤而不会重复入账。
func (s *Service) ClaimStageReward(ctx context.Context, req *playerv1.ClaimStageRewardRequest) (*playerv1.ClaimStageRewardReply, error) {
	playerID, stageID := req.GetPlayerId(), req.GetStageId()
	claimType := strings.TrimSpace(req.GetClaimType())
	if playerID <= 0 || stageID <= 0 || claimType == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id, stage_id and claim_type required")
	}
	meta, err := s.getStageMeta(ctx, stageID)
	if err != nil {
		return nil, err
	}
	if !meta.GetEnabled() {
		metrics.StageRewardClaimTotal.WithLabelValues("rejected").Inc()
		return &playerv1.ClaimStageRewardReply{Ok: false, Reason: "stage disabled"}, nil
	}
	progress, err := s.repo.GetProgress(ctx, playerID, stageID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query progress failed", err)
	}
	stars := int32(0)
	if progress != nil {
		stars = progress.Stars
	}

	var rw *reward.Reward
	var bizID string
	switch {
	case claimType == "first_clear":
		if stars < 1 {
			metrics.StageRewardClaimTotal.WithLabelValues("rejected").Inc()
			return &playerv1.ClaimStageRewardReply{Ok: false, Reason: "stage not cleared"}, nil
		}
		rw, err = reward.Parse(meta.GetFirstClearRewardJson())
		if err != nil {
			return nil, errs.Internal(ctx, s.logger, "invalid first clear reward config", err)
		}
		bizID = fmt.Sprintf("stage:%d:first", stageID)
	case strings.HasPrefix(claimType, "stars_"):
		required, perr := strconv.Atoi(strings.TrimPrefix(claimType, "stars_"))
		if perr != nil || required <= 0 || required > 3 {
			return nil, status.Error(codes.InvalidArgument, "invalid claim_type")
		}
		if int(stars) < required {
			metrics.StageRewardClaimTotal.WithLabelValues("rejected").Inc()
			return &playerv1.ClaimStageRewardReply{Ok: false, Reason: "stars not enough"}, nil
		}
		rewards, perr := reward.ParseMap(meta.GetStarRewardsJson())
		if perr != nil {
			return nil, errs.Internal(ctx, s.logger, "invalid star reward config", perr)
		}
		rw = rewards[claimType]
		if rw == nil {
			rw = rewards[strconv.Itoa(required)]
		}
		if rw == nil {
			metrics.StageRewardClaimTotal.WithLabelValues("rejected").Inc()
			return &playerv1.ClaimStageRewardReply{Ok: false, Reason: "reward not configured"}, nil
		}
		bizID = fmt.Sprintf("stage:%d:stars:%d", stageID, required)
	default:
		return nil, status.Error(codes.InvalidArgument, "invalid claim_type")
	}

	duplicate, err := s.repo.InsertRewardClaim(ctx, playerID, stageID, claimType, bizID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "save reward claim failed", err)
	}
	if err := s.grantStageReward(ctx, playerID, bizID, rw); err != nil {
		s.logger.Error("grant stage reward",
			zap.Int64("player_id", playerID), zap.Int32("stage_id", stageID),
			zap.String("claim_type", claimType), zap.String("biz_id", bizID), zap.Error(err))
		metrics.StageRewardClaimTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "grant reward failed")
	}
	if duplicate {
		metrics.StageRewardClaimTotal.WithLabelValues("duplicate").Inc()
	} else {
		metrics.StageRewardClaimTotal.WithLabelValues("ok").Inc()
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(playerID, 10))

	items := make([]*playerv1.ItemReward, 0, len(rw.Items))
	for _, it := range rw.Items {
		items = append(items, &playerv1.ItemReward{ItemId: it.ItemID, Count: it.Count})
	}
	return &playerv1.ClaimStageRewardReply{
		Ok:        true,
		Gold:      rw.Gold,
		Diamond:   rw.Diamond,
		Exp:       rw.Exp,
		Items:     items,
		Duplicate: duplicate,
	}, nil
}

// grantStageReward 使用统一 bizID 幂等发放关卡奖励。
func (s *Service) grantStageReward(ctx context.Context, playerID int64, bizID string, rw *reward.Reward) error {
	return s.grantReward(ctx, playerID, "stage_reward", bizID, rw)
}

// grantReward 以统一业务幂等键发放奖励：金币/钻石走 wallet 账本，
// 经验走 reward_ledger，道具走 inventory 流水；任一步失败可由调用方安全重试。
func (s *Service) grantReward(ctx context.Context, playerID int64, bizType, bizID string, rw *reward.Reward) error {
	if rw == nil || rw.IsEmpty() {
		return nil
	}
	if s.wallet != nil {
		if rw.Gold > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Gold, BizType: bizType, BizId: bizID, Currency: "gold",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit gold: %w", err)
			}
		}
		if rw.Diamond > 0 {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: playerID, Amount: rw.Diamond, BizType: bizType, BizId: bizID, Currency: "diamond",
			})
			cancel()
			if err != nil {
				return fmt.Errorf("credit diamond: %w", err)
			}
		}
		if rw.Exp > 0 {
			if _, err := s.repo.AddRewardIdempotent(ctx, playerID, 0, 0, rw.Exp, bizID+":exp"); err != nil {
				return fmt.Errorf("grant exp: %w", err)
			}
		}
	} else {
		if _, err := s.repo.AddRewardIdempotent(ctx, playerID, rw.Gold, rw.Diamond, rw.Exp, bizID); err != nil {
			return fmt.Errorf("grant local reward: %w", err)
		}
	}
	for _, it := range rw.Items {
		if s.inventory == nil {
			return fmt.Errorf("inventory client unavailable")
		}
		callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := s.inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
			PlayerId: playerID,
			ItemId:   it.ItemID,
			Count:    it.Count,
			BizId:    fmt.Sprintf("%s:item:%d", bizID, it.ItemID),
		})
		cancel()
		if err != nil {
			return fmt.Errorf("grant item %d: %w", it.ItemID, err)
		}
	}
	return nil
}

// getStageMeta 从 config 服务读取关卡目录元数据，缺失/不可用分别映射为 NotFound/Unavailable。
func (s *Service) getStageMeta(ctx context.Context, stageID int32) (*configv1.StageInfo, error) {
	if s.configCli == nil {
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	meta, err := s.configCli.GetStageMeta(callCtx, &configv1.GetStageMetaRequest{StageId: stageID})
	if err != nil {
		if st, ok := status.FromError(err); ok {
			switch st.Code() {
			case codes.NotFound:
				return nil, status.Error(codes.NotFound, "stage not found")
			case codes.InvalidArgument:
				return nil, status.Error(codes.InvalidArgument, st.Message())
			}
		}
		return nil, status.Error(codes.Unavailable, "config service unavailable")
	}
	return meta, nil
}

// HandleSettled 消费战斗结算事件：发放奖励并更新进度。
//
// 金币走 wallet 账本（biz_type=battle_reward, biz_id=battleID），
// 经验走 reward_ledger（biz_id=battleID:exp）；两者均幂等，
// 即使 NATS 重复投递也不会重复发奖。
func (s *Service) HandleSettled(ctx context.Context, evt event.BattleSettled) error {
	if evt.PlayerID <= 0 || evt.BattleID == "" {
		return fmt.Errorf("invalid battle settled event")
	}
	if _, err := s.ensurePlayer(ctx, evt.PlayerID); err != nil {
		return err
	}
	if evt.Gold > 0 {
		if s.wallet != nil {
			callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.wallet.Credit(callCtx, &walletv1.CreditRequest{
				PlayerId: evt.PlayerID,
				Amount:   evt.Gold,
				BizType:  "battle_reward",
				BizId:    evt.BattleID,
			})
			cancel()
			if err != nil {
				return err
			}
		} else if _, err := s.repo.AddRewardIdempotent(ctx, evt.PlayerID, evt.Gold, 0, 0, "battle:"+evt.BattleID); err != nil {
			return err
		}
	}
	if evt.Exp > 0 {
		bizID := "battle:" + evt.BattleID + ":exp"
		if s.wallet == nil {
			// 无 wallet 时金币与经验共用同一流水，避免重复插入
			bizID = "battle:" + evt.BattleID
		}
		if _, err := s.repo.AddRewardIdempotent(ctx, evt.PlayerID, 0, 0, evt.Exp, bizID); err != nil {
			return err
		}
	}
	if evt.StageID > 0 {
		if _, err := s.UpdateProgress(ctx, &playerv1.UpdateProgressRequest{
			PlayerId: evt.PlayerID,
			StageId:  evt.StageID,
			Stars:    evt.Stars,
			Ticks:    evt.Ticks,
		}); err != nil {
			return err
		}
	}
	_ = s.profileCache.Invalidate(ctx, strconv.FormatInt(evt.PlayerID, 10))
	if evt.Verified {
		if err := s.applyBattleSettledProgress(ctx, evt); err != nil {
			return err
		}
	}
	s.logger.Info("battle settled handled",
		zap.String("battle_id", evt.BattleID),
		zap.Int64("player_id", evt.PlayerID),
		zap.Int32("stars", evt.Stars),
	)
	return nil
}

// ensurePlayer 保证玩家资料存在，不存在则懒创建。
func (s *Service) ensurePlayer(ctx context.Context, playerID int64) (*model.Player, error) {
	p, err := s.repo.GetPlayer(ctx, playerID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	p = &model.Player{
		ID:        playerID,
		AccountID: playerID,
		Nickname:  fmt.Sprintf("player_%d", playerID),
		Level:     1,
	}
	if err := s.repo.CreatePlayer(ctx, p); err != nil {
		// 并发懒创建可能冲突，回查一次
		if p2, err2 := s.repo.GetPlayer(ctx, playerID); err2 == nil && p2 != nil {
			return p2, nil
		}
		return nil, err
	}
	return p, nil
}

func toProfile(p *model.Player) *playerv1.PlayerProfile {
	level := p.Level
	if level <= 0 {
		level = int32(1 + p.Exp/100)
	}
	return &playerv1.PlayerProfile{
		PlayerId: p.ID,
		Nickname: p.Nickname,
		Level:    level,
		Exp:      p.Exp,
		Gold:     p.Gold,
		Diamond:  p.Diamond,
		Avatar:   p.Avatar,
	}
}
