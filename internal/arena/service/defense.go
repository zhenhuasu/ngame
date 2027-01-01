package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	arenav1 "ngame/api/gen/go/arena/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	"ngame/engine"
	"ngame/internal/arena/model"
	"ngame/pkg/grpcx/errs"
	"ngame/pkg/lock"
	"ngame/pkg/metrics"
)

// GetDefense 查询玩家当前赛季生效的防守阵容快照。
func (s *Service) GetDefense(ctx context.Context, req *arenav1.GetDefenseRequest) (*arenav1.ArenaDefense, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	season, err := s.resolveSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	d, err := s.ensureCurrentDefense(ctx, season, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, status.Error(codes.NotFound, "defense not configured")
	}
	return defenseToProto(d), nil
}

// GetStatus 返回当前赛季、玩家积分排名、每日次数与当前防守阵容。
func (s *Service) GetStatus(ctx context.Context, req *arenav1.GetStatusRequest) (*arenav1.GetStatusReply, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	season, err := s.resolveSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	rating, err := s.ensureRating(ctx, season.SeasonID, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	rank, err := s.ratingRank(ctx, rating)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "compute rating rank failed", err)
	}
	used, err := s.repo.GetDailyCounter(ctx, season.SeasonID, req.GetPlayerId(), s.today())
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query daily counter failed", err)
	}
	left := season.DailyChallenges - used
	if left < 0 {
		left = 0
	}
	reply := &arenav1.GetStatusReply{
		Season:         seasonToProto(season),
		Rating:         ratingToProto(rating, rank),
		ChallengesUsed: used,
		ChallengesLeft: left,
	}
	if d, derr := s.ensureCurrentDefense(ctx, season, req.GetPlayerId()); derr == nil && d != nil {
		reply.Defense = defenseToProto(d)
	}
	return reply, nil
}

// SaveDefense 保存玩家新的防守阵容版本。
//
// 服务端只信任玩家上报的槽位与塔配置 ID，塔等级一律由 inventory 库存真实等级填充；
// 同时校验槽位范围、塔配置存在、技能属于该关卡配置，避免伪造阵容/等级。
func (s *Service) SaveDefense(ctx context.Context, req *arenav1.SaveDefenseRequest) (*arenav1.ArenaDefense, error) {
	if req.GetPlayerId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	season, err := s.requireChallengeSeason(ctx, req.GetSeasonId())
	if err != nil {
		return nil, err
	}
	base, _, err := s.stageConfig(ctx, season.StageID)
	if err != nil {
		return nil, err
	}
	if len(req.GetTowers()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one defense tower required")
	}
	if len(req.GetTowers()) > len(base.Slots) {
		return nil, status.Error(codes.InvalidArgument, "too many defense towers for stage slots")
	}
	owned, err := s.ownedTowerLevels(ctx, req.GetPlayerId())
	if err != nil {
		return nil, err
	}
	towerCfg := make(map[int32]engine.TowerConfig, len(base.Towers))
	for _, t := range base.Towers {
		towerCfg[t.ID] = t
	}
	skillCfg := make(map[int32]struct{}, len(base.Skills))
	for _, sk := range base.Skills {
		skillCfg[sk.ID] = struct{}{}
	}
	seenSlot := make(map[int32]struct{}, len(req.GetTowers()))
	towers := make([]model.TowerSnapshot, 0, len(req.GetTowers()))
	for _, dt := range req.GetTowers() {
		if dt.GetSlotId() < 0 || int(dt.GetSlotId()) >= len(base.Slots) {
			metrics.ArenaDefenseTotal.WithLabelValues("rejected").Inc()
			return nil, status.Error(codes.InvalidArgument, "defense slot out of range")
		}
		if _, dup := seenSlot[dt.GetSlotId()]; dup {
			return nil, status.Error(codes.InvalidArgument, "duplicate defense slot")
		}
		seenSlot[dt.GetSlotId()] = struct{}{}
		if _, ok := towerCfg[dt.GetTowerId()]; !ok {
			return nil, status.Error(codes.InvalidArgument, "unknown defense tower")
		}
		level, ok := owned[dt.GetTowerId()]
		if !ok || level <= 0 {
			return nil, status.Error(codes.FailedPrecondition, "tower not owned")
		}
		// 以库存真实等级覆盖客户端上报等级；同时不超过配置最大等级防止异常数据。
		if maxLv := towerCfg[dt.GetTowerId()].MaxLevel; maxLv > 0 && level > maxLv {
			level = maxLv
		}
		towers = append(towers, model.TowerSnapshot{
			SlotID: dt.GetSlotId(), TowerID: dt.GetTowerId(), Level: level,
		})
	}
	// 槽位按升序保存，保证同阵容重复保存的配置 JSON 稳定。
	sort.Slice(towers, func(i, j int) bool { return towers[i].SlotID < towers[j].SlotID })
	skills := make([]int32, 0, len(req.GetSkillIds()))
	seenSkill := make(map[int32]struct{}, len(req.GetSkillIds()))
	for _, id := range req.GetSkillIds() {
		if _, ok := skillCfg[id]; !ok {
			return nil, status.Error(codes.InvalidArgument, "unknown defense skill")
		}
		if _, dup := seenSkill[id]; dup {
			continue
		}
		seenSkill[id] = struct{}{}
		skills = append(skills, id)
	}
	if len(skills) > len(base.Skills) {
		return nil, status.Error(codes.InvalidArgument, "too many defense skills")
	}
	towersJSON, _ := json.Marshal(towers)
	skillsJSON, _ := json.Marshal(skills)
	row := &model.Defense{
		PlayerID: req.GetPlayerId(), SeasonID: season.SeasonID,
		StageID: season.StageID, TowersJSON: string(towersJSON), SkillIDsJSON: string(skillsJSON),
		CreatedAt: s.now(),
	}
	// 同一玩家并发保存时用分布式锁串行计算版本号，DB 唯一键作为最终兜底。
	if s.rdb != nil {
		key := fmt.Sprintf("lock:arena:defense:%d:%d", season.SeasonID, req.GetPlayerId())
		release, ok, lerr := lock.Acquire(ctx, s.rdb, key, 5*time.Second)
		if lerr != nil {
			return nil, status.Error(codes.Unavailable, "acquire defense lock failed")
		}
		if !ok {
			return nil, status.Error(codes.Aborted, "defense save in progress")
		}
		defer release()
	}
	if err := s.repo.SaveDefense(ctx, row); err != nil {
		metrics.ArenaDefenseTotal.WithLabelValues("failed").Inc()
		return nil, errs.Internal(ctx, s.logger, "save defense failed", err)
	}
	metrics.ArenaDefenseTotal.WithLabelValues("ok").Inc()
	return defenseToProto(row), nil
}

// ownedTowerLevels 从 inventory 读取玩家真实防御塔与等级，按 tower_id 建索引。
func (s *Service) ownedTowerLevels(ctx context.Context, playerID int64) (map[int32]int32, error) {
	if s.inventory == nil {
		return nil, status.Error(codes.Unavailable, "inventory service unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	reply, err := s.inventory.GetTowers(callCtx, &inventoryv1.GetTowersRequest{PlayerId: playerID})
	if err != nil {
		metrics.ArenaDependencyDegradedTotal.WithLabelValues("inventory").Inc()
		return nil, status.Error(codes.Unavailable, "inventory service unavailable")
	}
	out := make(map[int32]int32, len(reply.GetTowers()))
	for _, t := range reply.GetTowers() {
		if t.GetTowerId() > 0 && t.GetLevel() > 0 {
			out[t.GetTowerId()] = t.GetLevel()
		}
	}
	return out, nil
}

// ensureCurrentDefense 返回玩家当前赛季防守快照；若尚未配置且玩家拥有可用防御塔，
// 则按库存真实塔等级自动生成版本 1 的默认防守阵容并落库，作为被挑战的基础保障。
func (s *Service) ensureCurrentDefense(ctx context.Context, season *model.Season, playerID int64) (*model.Defense, error) {
	d, err := s.repo.GetCurrentDefense(ctx, season.SeasonID, playerID)
	if err != nil {
		return nil, errs.Internal(ctx, s.logger, "query defense failed", err)
	}
	if d != nil {
		return d, nil
	}
	// 没有可用的 inventory 客户端时不做默认生成，由玩家主动保存阵容。
	if s.inventory == nil {
		return nil, nil
	}
	owned, err := s.ownedTowerLevels(ctx, playerID)
	if err != nil {
		return nil, err
	}
	if len(owned) == 0 {
		return nil, nil
	}
	base, _, err := s.stageConfig(ctx, season.StageID)
	if err != nil {
		return nil, err
	}
	towerCfg := make(map[int32]engine.TowerConfig, len(base.Towers))
	for _, t := range base.Towers {
		towerCfg[t.ID] = t
	}
	ids := make([]int32, 0, len(owned))
	for id, lv := range owned {
		if lv <= 0 {
			continue
		}
		if _, ok := towerCfg[id]; ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	limit := len(ids)
	if limit > len(base.Slots) {
		limit = len(base.Slots)
	}
	if limit == 0 {
		return nil, nil
	}
	towers := make([]model.TowerSnapshot, 0, limit)
	for i := 0; i < limit; i++ {
		level := owned[ids[i]]
		if maxLv := towerCfg[ids[i]].MaxLevel; maxLv > 0 && level > maxLv {
			level = maxLv
		}
		towers = append(towers, model.TowerSnapshot{SlotID: int32(i), TowerID: ids[i], Level: level})
	}
	towersJSON, _ := json.Marshal(towers)
	skills := make([]int32, 0)
	if len(base.Skills) > 1 {
		// 默认只装备第一个防御型/伤害技能，避免未配置玩家的防守技能过强。
		skills = append(skills, base.Skills[0].ID)
	}
	skillsJSON, _ := json.Marshal(skills)
	row := &model.Defense{
		PlayerID: playerID, SeasonID: season.SeasonID, StageID: season.StageID,
		TowersJSON: string(towersJSON), SkillIDsJSON: string(skillsJSON), CreatedAt: s.now(),
	}
	if err := s.repo.SaveDefense(ctx, row); err != nil {
		// 并发下可能已被其他请求创建版本 1，再读一次即可。
		if latest, gerr := s.repo.GetCurrentDefense(ctx, season.SeasonID, playerID); gerr == nil && latest != nil {
			return latest, nil
		}
		return nil, errs.Internal(ctx, s.logger, "create default defense failed", err)
	}
	return row, nil
}

// parseDefenseTowers 解析防守快照中的塔列表，格式异常时返回错误。
func parseDefenseTowers(raw string) ([]model.TowerSnapshot, error) {
	if raw == "" {
		return nil, nil
	}
	var towers []model.TowerSnapshot
	if err := json.Unmarshal([]byte(raw), &towers); err != nil {
		return nil, fmt.Errorf("parse defense towers: %w", err)
	}
	return towers, nil
}

// parseDefenseSkills 解析防守快照中的技能 ID 列表，格式异常时返回错误。
func parseDefenseSkills(raw string) ([]int32, error) {
	if raw == "" {
		return nil, nil
	}
	var skills []int32
	if err := json.Unmarshal([]byte(raw), &skills); err != nil {
		return nil, fmt.Errorf("parse defense skills: %w", err)
	}
	return skills, nil
}

// defenseToProto 将防守快照模型转换为 gRPC 消息；内容解析失败时返回空数组避免影响状态查询。
func defenseToProto(d *model.Defense) *arenav1.ArenaDefense {
	if d == nil {
		return nil
	}
	out := &arenav1.ArenaDefense{
		PlayerId: d.PlayerID, SeasonId: d.SeasonID, Version: d.Version,
		StageId: d.StageID, UpdatedAt: d.CreatedAt.Unix(),
	}
	if towers, err := parseDefenseTowers(d.TowersJSON); err == nil {
		for _, t := range towers {
			out.Towers = append(out.Towers, &arenav1.DefenseTower{
				SlotId: t.SlotID, TowerId: t.TowerID, Level: t.Level,
			})
		}
	}
	if skills, err := parseDefenseSkills(d.SkillIDsJSON); err == nil {
		out.SkillIds = skills
	}
	return out
}

// buildArenaConfig 基于赛季关卡配置与防守快照生成完整有效的竞技场引擎配置。
//
// 防守塔引用与等级在保存时已校验，这里再次校验防止关卡配置变更导致非法配置；
// 进攻兵种由关卡敌人数值推导（花费取自击杀奖励、对塔伤害取自对基地伤害的 10 倍），
// 所有派生参数固定写入配置 JSON 并由 battle 完整重放，保证客户端与服务端逐 tick 一致。
func (s *Service) buildArenaConfig(ctx context.Context, season *model.Season, defense *model.Defense) (engine.Config, int32, error) {
	if defense == nil {
		return engine.Config{}, 0, status.Error(codes.FailedPrecondition, "defender has no defense lineup")
	}
	base, version, err := s.stageConfig(ctx, season.StageID)
	if err != nil {
		return engine.Config{}, 0, err
	}
	if base == nil || len(base.Enemies) == 0 || len(base.Towers) == 0 || len(base.Slots) == 0 {
		var cause error
		if base == nil {
			cause = fmt.Errorf("stage %d config missing", season.StageID)
		} else {
			cause = fmt.Errorf("stage %d config incomplete: enemies=%d towers=%d slots=%d",
				season.StageID, len(base.Enemies), len(base.Towers), len(base.Slots))
		}
		return engine.Config{}, 0, errs.Internal(ctx, s.logger, "arena stage config incomplete", cause)
	}
	towers, err := parseDefenseTowers(defense.TowersJSON)
	if err != nil {
		return engine.Config{}, 0, errs.Internal(ctx, s.logger, "invalid defense towers", err)
	}
	defSkills, err := parseDefenseSkills(defense.SkillIDsJSON)
	if err != nil {
		return engine.Config{}, 0, errs.Internal(ctx, s.logger, "invalid defense skills", err)
	}
	towerIDs := make(map[int32]engine.TowerConfig, len(base.Towers))
	for _, t := range base.Towers {
		towerIDs[t.ID] = t
	}
	defTowers := make([]engine.ArenaTowerConfig, 0, len(towers))
	seenSlot := make(map[int32]struct{}, len(towers))
	for _, t := range towers {
		if _, ok := towerIDs[t.TowerID]; !ok {
			return engine.Config{}, 0, status.Error(codes.FailedPrecondition, "defense tower no longer exists in stage config")
		}
		if t.SlotID < 0 || int(t.SlotID) >= len(base.Slots) {
			return engine.Config{}, 0, status.Error(codes.FailedPrecondition, "defense slot no longer exists in stage config")
		}
		if _, dup := seenSlot[t.SlotID]; dup {
			return engine.Config{}, 0, status.Error(codes.FailedPrecondition, "duplicate defense slot")
		}
		seenSlot[t.SlotID] = struct{}{}
		defTowers = append(defTowers, engine.ArenaTowerConfig{
			SlotID: t.SlotID, TowerID: t.TowerID, Level: t.Level,
		})
	}
	skillIDs := make(map[int32]struct{}, len(base.Skills))
	attackerSkills := make([]int32, 0, len(base.Skills))
	for _, sk := range base.Skills {
		skillIDs[sk.ID] = struct{}{}
		attackerSkills = append(attackerSkills, sk.ID)
	}
	filteredDefSkills := make([]int32, 0, len(defSkills))
	for _, id := range defSkills {
		if _, ok := skillIDs[id]; !ok {
			return engine.Config{}, 0, status.Error(codes.FailedPrecondition, "defense skill no longer exists in stage config")
		}
		filteredDefSkills = append(filteredDefSkills, id)
	}
	units := make([]engine.ArenaUnitConfig, 0, len(base.Enemies))
	for _, ec := range base.Enemies {
		cost := ec.Reward
		if cost <= 0 {
			cost = 10
		}
		towerDamage := ec.Damage * 10
		if towerDamage <= 0 {
			towerDamage = 10
		}
		units = append(units, engine.ArenaUnitConfig{
			EnemyID:             ec.ID,
			Cost:                cost,
			CooldownTicks:       2,
			MaxAlive:            s.cfg.UnitMaxAlive,
			TowerDamage:         towerDamage,
			AttackIntervalTicks: s.cfg.UnitAttackIntervalTicks,
			AttackRange:         s.cfg.UnitAttackRange,
			// 兵种抵达终点对防守基地的伤害与拆塔伤害同源（PvE 伤害放大 10 倍），
			// 否则默认关卡 BaseHP=1000、军费 500、单价 10 时总伤害上限不足以摧毁基地。
			BaseDamage: towerDamage,
		})
	}
	ec := *base
	ec.Mode = engine.ModeArena
	ec.EngineVersion = engine.EngineVersionMechanics
	if ec.MaxTick <= 0 {
		ec.MaxTick = 3000
	}
	if ec.BaseHP <= 0 {
		ec.BaseHP = 1000
	}
	if ec.StartGold <= 0 {
		ec.StartGold = 500
	}
	ec.Arena = &engine.ArenaConfig{
		DefenderTowers:             defTowers,
		AttackerUnits:              units,
		AttackerSkills:             attackerSkills,
		DefenderSkills:             filteredDefSkills,
		DeployCooldownTicks:        s.cfg.DeployCooldownTicks,
		TowerHPBase:                s.cfg.TowerHPBase,
		TowerHPPerLevel:            s.cfg.TowerHPPerLevel,
		DefenderSkillIntervalTicks: s.cfg.DefenderSkillIntervalTicks,
	}
	if err := ec.Validate(); err != nil {
		return engine.Config{}, 0, errs.Internal(ctx, s.logger, "invalid arena config", err)
	}
	return ec, version, nil
}
