package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	"ngame/internal/arena/model"
	"ngame/pkg/event"
	"ngame/pkg/metrics"
)

// ListOpponents 按积分排名返回可挑战的对手及防守阵容摘要。
func (s *Service) ListOpponents(ctx context.Context, req *arenav1.ListOpponentsRequest) (*arenav1.ListOpponentsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	season, err := s.requireChallengeSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	if _, err := s.ensureRating(ctx, season.SeasonID, req.GetPlayerId()); err != nil {
		return nil, err
	}
	limit := normalizeLimit(int(req.GetLimit()), int(s.cfg.OpponentCount), 50)
	rows, err := s.repo.ListRatings(ctx, season.SeasonID, limit+1)
	if err != nil {
		return nil, status.Error(codes.Internal, "list opponents failed")
	}
	out := make([]*arenav1.OpponentInfo, 0, limit)
	for i := range rows {
		if len(out) >= limit {
			break
		}
		row := &rows[i]
		if row.PlayerID == req.GetPlayerId() {
			continue
		}
		def, derr := s.ensureCurrentDefense(ctx, season, row.PlayerID)
		if derr != nil {
			s.logger.Warn("ensure opponent defense failed",
				zap.Int64("player_id", row.PlayerID), zap.Error(derr))
			continue
		}
		if def == nil {
			continue
		}
		info := &arenav1.OpponentInfo{
			PlayerId:       row.PlayerID,
			Nickname:       s.playerNickname(ctx, row.PlayerID),
			Rating:         row.Rating,
			DefenseVersion: def.Version,
			StageId:        def.StageID,
		}
		if rank, rerr := s.ratingRank(ctx, row); rerr == nil {
			info.Rank = rank
		}
		if towers, terr := parseDefenseTowers(def.TowersJSON); terr == nil {
			for _, t := range towers {
				info.Towers = append(info.Towers, &arenav1.DefenseTower{
					SlotId: t.SlotID, TowerId: t.TowerID, Level: t.Level,
				})
			}
		}
		if skills, serr := parseDefenseSkills(def.SkillIDsJSON); serr == nil {
			info.SkillIds = skills
		}
		out = append(out, info)
	}
	return &arenav1.ListOpponentsReply{SeasonId: season.SeasonID, Opponents: out}, nil
}

// playerNickname 查询对手昵称；玩家服务异常时降级为空串不影响挑战列表。
func (s *Service) playerNickname(ctx context.Context, playerID int64) string {
	if s.player == nil || playerID <= 0 {
		return ""
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	profile, err := s.player.GetProfile(callCtx, &playerv1.GetProfileRequest{PlayerId: playerID})
	if err != nil {
		metrics.ArenaDependencyDegradedTotal.WithLabelValues("player").Inc()
		return ""
	}
	return profile.GetNickname()
}

// StartChallenge 校验次数与阵容、生成有效竞技场配置并创建战斗。
//
// 流程：校验赛季/对手 → 读取并确保对手防守快照 → 生成完整有效配置 →
// 原子扣减每日次数 → 调 battle.StartArena 锁定战斗态 → 落库挑战记录。
// 战斗创建失败会归还每日次数，避免玩家因下游故障损失次数。
func (s *Service) StartChallenge(ctx context.Context, req *arenav1.StartChallengeRequest) (*arenav1.StartChallengeReply, error) {
	if req.GetPlayerId() <= 0 || req.GetOpponentId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and opponent_id required")
	}
	if req.GetPlayerId() == req.GetOpponentId() {
		return nil, status.Error(codes.InvalidArgument, "cannot challenge yourself")
	}
	season, err := s.requireChallengeSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	if _, err := s.ensureRating(ctx, season.SeasonID, req.GetPlayerId()); err != nil {
		return nil, err
	}
	if _, err := s.ensureRating(ctx, season.SeasonID, req.GetOpponentId()); err != nil {
		return nil, err
	}
	defense, err := s.ensureCurrentDefense(ctx, season, req.GetOpponentId())
	if err != nil {
		return nil, err
	}
	if defense == nil {
		return nil, status.Error(codes.FailedPrecondition, "opponent defense not ready")
	}
	effective, configVersion, err := s.buildArenaConfig(ctx, season, defense)
	if err != nil {
		return nil, err
	}
	configJSON, err := json.Marshal(effective)
	if err != nil {
		return nil, status.Error(codes.Internal, "marshal arena config failed")
	}
	day := s.today()
	now := s.now()
	_, allowed, err := s.repo.IncrementDailyCounter(ctx, season.SeasonID, req.GetPlayerId(), day, season.DailyChallenges, now)
	if err != nil {
		metrics.ArenaChallengesTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Internal, "increment daily challenge counter failed")
	}
	if !allowed {
		metrics.ArenaChallengesTotal.WithLabelValues("rejected").Inc()
		return nil, status.Error(codes.ResourceExhausted, "daily challenge limit reached")
	}
	if s.battle == nil {
		_ = s.repo.DecrementDailyCounter(ctx, season.SeasonID, req.GetPlayerId(), day, now)
		metrics.ArenaChallengesTotal.WithLabelValues("failed").Inc()
		return nil, status.Error(codes.Unavailable, "battle service unavailable")
	}
	challengeID := s.ids.Next()
	seed := s.randomSeed()
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	started, err := s.battle.StartArena(callCtx, &battlev1.StartArenaRequest{
		PlayerId: req.GetPlayerId(), ArenaChallengeId: challengeID,
		DefenderId: req.GetOpponentId(), Seed: seed,
		ConfigVersion: configVersion, ConfigJson: string(configJSON),
	})
	cancel()
	if err != nil || started.GetBattleId() == "" {
		_ = s.repo.DecrementDailyCounter(ctx, season.SeasonID, req.GetPlayerId(), day, now)
		metrics.ArenaChallengesTotal.WithLabelValues("failed").Inc()
		s.logger.Warn("start arena battle failed", zap.Int64("player_id", req.GetPlayerId()), zap.Error(err))
		return nil, status.Error(codes.Unavailable, "battle service unavailable")
	}
	ch := &model.Challenge{
		ChallengeID: challengeID, SeasonID: season.SeasonID,
		AttackerID: req.GetPlayerId(), DefenderID: req.GetOpponentId(),
		DefenseVersion: defense.Version, StageID: season.StageID,
		Seed: started.GetSeed(), BattleID: started.GetBattleId(),
		Status: model.ChallengeStatusPending, CreatedAt: now,
	}
	if ch.Seed == 0 {
		ch.Seed = seed
	}
	if err := s.repo.CreateChallenge(ctx, ch); err != nil {
		_ = s.repo.DecrementDailyCounter(ctx, season.SeasonID, req.GetPlayerId(), day, now)
		metrics.ArenaChallengesTotal.WithLabelValues("failed").Inc()
		s.logger.Error("create arena challenge failed", zap.Int64("challenge_id", challengeID), zap.Error(err))
		return nil, status.Error(codes.Internal, "create challenge failed")
	}
	metrics.ArenaChallengesTotal.WithLabelValues("ok").Inc()
	configOut := started.GetConfigJson()
	if configOut == "" {
		configOut = string(configJSON)
	}
	return &arenav1.StartChallengeReply{
		ChallengeId:   challengeID,
		BattleId:      started.GetBattleId(),
		Seed:          ch.Seed,
		ConfigJson:    configOut,
		ConfigVersion: started.GetConfigVersion(),
		EngineVersion: started.GetEngineVersion(),
		Challenge:     challengeToProto(ch),
	}, nil
}

// GetChallenge 查询单场挑战结果；仅挑战的进攻方或防守方可查看。
func (s *Service) GetChallenge(ctx context.Context, req *arenav1.GetChallengeRequest) (*arenav1.ArenaChallenge, error) {
	if req.GetPlayerId() <= 0 || req.GetChallengeId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id and challenge_id required")
	}
	ch, err := s.repo.GetChallenge(ctx, req.GetChallengeId())
	if err != nil {
		return nil, status.Error(codes.Internal, "query challenge failed")
	}
	if ch == nil {
		return nil, status.Error(codes.NotFound, "challenge not found")
	}
	if ch.AttackerID != req.GetPlayerId() && ch.DefenderID != req.GetPlayerId() {
		return nil, status.Error(codes.PermissionDenied, "challenge not owned by player")
	}
	return challengeToProto(ch), nil
}

// ListReports 查询玩家作为进攻方/防守方的历史战报。
func (s *Service) ListReports(ctx context.Context, req *arenav1.ListReportsRequest) (*arenav1.ListReportsReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	seasonID := req.GetSeasonId()
	if seasonID <= 0 {
		if season, err := s.resolveSeason(ctx, 0); err == nil && season != nil {
			seasonID = season.SeasonID
		} else {
			return &arenav1.ListReportsReply{}, nil
		}
	}
	limit := normalizeLimit(int(req.GetLimit()), 20, 100)
	rows, err := s.repo.ListChallengesByPlayer(ctx, req.GetPlayerId(), seasonID, normalizeRole(req.GetRole()), limit)
	if err != nil {
		return nil, status.Error(codes.Internal, "list arena reports failed")
	}
	out := make([]*arenav1.ArenaChallenge, 0, len(rows))
	for i := range rows {
		out = append(out, challengeToProto(&rows[i]))
	}
	return &arenav1.ListReportsReply{Reports: out}, nil
}

// GetRank 返回赛季积分排行榜与玩家自身排名（DB 为权威，Redis ZSet 同步加速）。
func (s *Service) GetRank(ctx context.Context, req *arenav1.GetRankRequest) (*arenav1.GetRankReply, error) {
	season, err := s.resolveSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	limit := normalizeLimit(int(req.GetLimit()), 20, int(s.cfg.LeaderboardSize))
	rows, err := s.repo.ListRatings(ctx, season.SeasonID, limit)
	if err != nil {
		return nil, status.Error(codes.Internal, "list arena rank failed")
	}
	reply := &arenav1.GetRankReply{SeasonId: season.SeasonID}
	for i := range rows {
		r := &rows[i]
		reply.Entries = append(reply.Entries, &arenav1.RankEntry{
			PlayerId: r.PlayerID, Rating: r.Rating, Rank: int32(i + 1),
			Wins: r.Wins, Losses: r.Losses,
		})
	}
	if req.GetPlayerId() > 0 {
		rating, rerr := s.ensureRating(ctx, season.SeasonID, req.GetPlayerId())
		if rerr == nil && rating != nil {
			reply.SelfRating = rating.Rating
			if rank, kerr := s.ratingRank(ctx, rating); kerr == nil {
				reply.SelfRank = rank
			}
		}
	}
	return reply, nil
}

// HandleChallengeSettled 消费 battle 发布的竞技场挑战结算事件并幂等更新积分/战报/排行。
//
// 幂等由三层保证：挑战状态 pending→settled 条件更新、积分流水 (challenge_id, player_id)
// 唯一键、消息队列 durable consumer；重复投递或并发消费只会生效一次。
func (s *Service) HandleChallengeSettled(ctx context.Context, evt event.ArenaChallengeSettled) error {
	if evt.ChallengeID <= 0 {
		return nil
	}
	ch, err := s.repo.GetChallenge(ctx, evt.ChallengeID)
	if err != nil {
		return fmt.Errorf("query arena challenge: %w", err)
	}
	if ch == nil {
		s.logger.Warn("arena challenge not found for settled event",
			zap.Int64("challenge_id", evt.ChallengeID), zap.String("battle_id", evt.BattleID))
		return nil
	}
	if ch.BattleID != "" && evt.BattleID != "" && ch.BattleID != evt.BattleID {
		s.logger.Warn("arena settled event battle mismatch",
			zap.Int64("challenge_id", evt.ChallengeID),
			zap.String("expected", ch.BattleID), zap.String("got", evt.BattleID))
		return nil
	}
	if ch.Status != model.ChallengeStatusPending {
		metrics.ArenaSettledTotal.WithLabelValues("duplicate").Inc()
		return nil
	}
	if !evt.Verified {
		summary := "verify rejected"
		if evt.Reason != "" {
			summary = truncate("verify rejected: "+evt.Reason, 250)
		}
		if err := s.repo.UpdateChallengeStatus(ctx, ch.ChallengeID, model.ChallengeStatusFailed, summary, s.now()); err != nil {
			return fmt.Errorf("mark arena challenge failed: %w", err)
		}
		metrics.ArenaSettledTotal.WithLabelValues("rejected").Inc()
		return nil
	}
	season, err := s.repo.GetSeason(ctx, ch.SeasonID)
	if err != nil {
		return fmt.Errorf("query arena season: %w", err)
	}
	if season == nil {
		_ = s.repo.UpdateChallengeStatus(ctx, ch.ChallengeID, model.ChallengeStatusFailed, "season missing", s.now())
		metrics.ArenaSettledTotal.WithLabelValues("failed").Inc()
		return nil
	}
	now := s.now()
	// 正常挑战在 StartChallenge 已为双方建积分记录；异常/历史数据缺失时在结算前幂等补齐，
	// 避免 applyRatingTx 以 0 分作为初始积分写入，导致首次胜利只得到 +20 而非初始分 +20。
	if _, err := s.ensureRating(ctx, ch.SeasonID, ch.AttackerID); err != nil {
		return fmt.Errorf("ensure attacker rating: %w", err)
	}
	if ch.DefenderID > 0 && ch.DefenderID != ch.AttackerID {
		if _, err := s.ensureRating(ctx, ch.SeasonID, ch.DefenderID); err != nil {
			return fmt.Errorf("ensure defender rating: %w", err)
		}
	}
	attackerDelta, defenderDelta := int32(0), int32(0)
	attackerReason, defenderReason := "arena_win", "arena_defense_loss"
	if evt.Won {
		attackerDelta = season.WinPoints
		if attackerDelta < 0 {
			attackerDelta = 0
		}
	} else {
		attackerDelta = season.LosePoints
		if attackerDelta > 0 {
			attackerDelta = -attackerDelta
		}
		attackerReason, defenderReason = "arena_lose", "defense_win"
		defenderDelta = s.defenseWinDelta(ctx, season, ch.DefenderID, now)
	}
	ch.DestroyedTowers = evt.DestroyedTowers
	ch.DefenseBaseHP = evt.DefenseBaseHP
	ch.AttackerWon = evt.Won
	ch.Summary = truncate(fmt.Sprintf("won=%t;ticks=%d;towers=%d;base_hp=%d",
		evt.Won, evt.Ticks, evt.DestroyedTowers, evt.DefenseBaseHP), 250)
	already, err := s.repo.SettleChallenge(ctx, ch, attackerDelta, defenderDelta, evt.Won,
		attackerReason, defenderReason, now)
	if err != nil {
		metrics.ArenaSettledTotal.WithLabelValues("failed").Inc()
		return fmt.Errorf("settle arena challenge: %w", err)
	}
	if already {
		metrics.ArenaSettledTotal.WithLabelValues("duplicate").Inc()
		return nil
	}
	// 重新读取结算后的积分，用于同步 ZSet 与异常胜率检测。
	attackerRating, _ := s.repo.GetRating(ctx, ch.SeasonID, ch.AttackerID)
	var defenderRating *model.PlayerRating
	if ch.DefenderID > 0 && ch.DefenderID != ch.AttackerID {
		defenderRating, _ = s.repo.GetRating(ctx, ch.SeasonID, ch.DefenderID)
	}
	s.updateLeaderboard(ctx, ch.SeasonID, attackerRating, defenderRating)
	s.detectAnomaly(ctx, evt, ch, attackerRating)
	metrics.ArenaSettledTotal.WithLabelValues("ok").Inc()
	return nil
}

// defenseWinDelta 计算防守方本次防守成功的积分增量，并受赛季每日防守收益上限约束。
func (s *Service) defenseWinDelta(ctx context.Context, season *model.Season, defenderID int64, now time.Time) int32 {
	if defenderID <= 0 || season.DefenseWinPoints <= 0 {
		return 0
	}
	delta := season.DefenseWinPoints
	if season.DefenseDailyCap <= 0 {
		return delta
	}
	start, end := dayRange(now)
	earned, err := s.repo.SumDefenseWinToday(ctx, season.SeasonID, defenderID, start, end)
	if err != nil {
		// 统计失败时保守不发防守收益，避免突破每日上限导致通胀。
		s.logger.Warn("sum defense win today failed",
			zap.Int64("player_id", defenderID), zap.Error(err))
		return 0
	}
	remaining := season.DefenseDailyCap - earned
	if remaining <= 0 {
		return 0
	}
	if delta > remaining {
		delta = remaining
	}
	return delta
}

// detectAnomaly 对短时击破与异常高胜率发布 risk.event 并打点。
func (s *Service) detectAnomaly(ctx context.Context, evt event.ArenaChallengeSettled, ch *model.Challenge, rating *model.PlayerRating) {
	if !evt.Won {
		return
	}
	if evt.Ticks > 0 && evt.Ticks <= s.cfg.AnomalyFastWinTicks {
		detail, _ := json.Marshal(map[string]any{
			"challenge_id": ch.ChallengeID, "ticks": evt.Ticks,
			"destroyed_towers": evt.DestroyedTowers, "fast_win_ticks": s.cfg.AnomalyFastWinTicks,
		})
		s.publishRisk(ctx, "arena_fast_win", "warn", ch.AttackerID, ch.BattleID, string(detail))
		metrics.ArenaRiskEventsTotal.WithLabelValues("fast_win").Inc()
	}
	if rating == nil {
		return
	}
	totalGames := rating.Wins + rating.Losses
	if totalGames < s.cfg.AnomalyMinSamples {
		return
	}
	rate := float64(rating.Wins) * 100 / float64(totalGames)
	if rate >= float64(s.cfg.AnomalyWinRatePercent) {
		detail, _ := json.Marshal(map[string]any{
			"challenge_id": ch.ChallengeID, "wins": rating.Wins, "losses": rating.Losses,
			"win_rate_percent": rate, "threshold_percent": s.cfg.AnomalyWinRatePercent,
		})
		s.publishRisk(ctx, "arena_high_win_rate", "warn", ch.AttackerID, ch.BattleID, string(detail))
		metrics.ArenaRiskEventsTotal.WithLabelValues("high_win_rate").Inc()
	}
}

// seasonToProto 将赛季模型转换为 gRPC 消息。
func seasonToProto(season *model.Season) *arenav1.ArenaSeason {
	if season == nil {
		return nil
	}
	return &arenav1.ArenaSeason{
		SeasonId: season.SeasonID, Name: season.Name,
		StartAt: season.StartAt, EndAt: season.EndAt, Status: season.Status,
		StageId: season.StageID, DailyChallenges: season.DailyChallenges,
		WinPoints: season.WinPoints, LosePoints: season.LosePoints,
		DefenseWinPoints: season.DefenseWinPoints, DefenseDailyCap: season.DefenseDailyCap,
		RewardRulesJson: season.RewardRulesJSON, TopN: season.TopN, SettledAt: season.SettledAt,
	}
}

// ratingToProto 将积分模型转换为 gRPC 消息。
func ratingToProto(r *model.PlayerRating, rank int32) *arenav1.RatingInfo {
	if r == nil {
		return nil
	}
	return &arenav1.RatingInfo{
		PlayerId: r.PlayerID, SeasonId: r.SeasonID, Rating: r.Rating,
		Wins: r.Wins, Losses: r.Losses, DefenseWins: r.DefenseWins,
		DefenseLosses: r.DefenseLosses, Rank: rank,
	}
}

// challengeToProto 将挑战模型转换为 gRPC 消息。
func challengeToProto(ch *model.Challenge) *arenav1.ArenaChallenge {
	if ch == nil {
		return nil
	}
	out := &arenav1.ArenaChallenge{
		ChallengeId: ch.ChallengeID, SeasonId: ch.SeasonID,
		AttackerId: ch.AttackerID, DefenderId: ch.DefenderID,
		DefenseVersion: ch.DefenseVersion, StageId: ch.StageID,
		Status: ch.Status, AttackerWon: ch.AttackerWon, Seed: ch.Seed,
		BattleId: ch.BattleID, DestroyedTowers: ch.DestroyedTowers,
		DefenseBaseHp:       ch.DefenseBaseHP,
		AttackerRatingDelta: ch.AttackerRatingDelta,
		DefenderRatingDelta: ch.DefenderRatingDelta,
		Summary:             ch.Summary, CreatedAt: ch.CreatedAt.Unix(), SettledAt: ch.SettledAt,
	}
	if ch.CreatedAt.IsZero() {
		out.CreatedAt = 0
	}
	return out
}
