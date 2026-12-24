package engine

// pathData 是预计算好每段长度的路径，避免移动/索敌时重复开方。
type pathData struct {
	points   []Point
	segLen   []int64
	totalLen int64
}

// buildPaths 将配置路径转换为运行时数据，兼容旧版单 Path 与新版多 Paths。
func buildPaths(paths [][]Point) []pathData {
	out := make([]pathData, 0, len(paths))
	for _, pts := range paths {
		pd := pathData{points: pts}
		for i := 0; i+1 < len(pts); i++ {
			l := isqrt(distSq(pts[i], pts[i+1]))
			pd.segLen = append(pd.segLen, l)
			pd.totalLen += l
		}
		out = append(out, pd)
	}
	return out
}

// posAt 返回指定路径上行进 dist 后的定点坐标。
func (s *Simulation) posAt(pathIdx int32, dist int64) Point {
	if pathIdx < 0 || int(pathIdx) >= len(s.paths) {
		return Point{}
	}
	pd := &s.paths[pathIdx]
	if len(pd.points) == 0 {
		return Point{}
	}
	if dist <= 0 {
		return pd.points[0]
	}
	remain := dist
	for i := 0; i < len(pd.segLen); i++ {
		if remain <= pd.segLen[i] {
			from := pd.points[i]
			to := pd.points[i+1]
			l := pd.segLen[i]
			if l == 0 {
				return to
			}
			return Point{
				X: from.X + (to.X-from.X)*remain/l,
				Y: from.Y + (to.Y-from.Y)*remain/l,
			}
		}
		remain -= pd.segLen[i]
	}
	return pd.points[len(pd.points)-1]
}

// pathTotal 返回指定路径总长度。
func (s *Simulation) pathTotal(pathIdx int32) int64 {
	if pathIdx < 0 || int(pathIdx) >= len(s.paths) {
		return 0
	}
	return s.paths[pathIdx].totalLen
}

// scaleStat 按万分比成长缩放属性；scaleBP=0 表示不缩放（保持阶段一原值）。
func scaleStat(value, scaleBP int64) int64 {
	if scaleBP == 0 || value <= 0 {
		return value
	}
	out := value * (bpBase + scaleBP) / bpBase
	if out < 1 {
		out = 1
	}
	return out
}

// newEnemy 按配置创建运行时敌人并分配递增 ID。
func (s *Simulation) newEnemy(ec EnemyConfig, pathIdx int32, dist int64, waveIdx int32, hpBP, speedBP, rewardBP, damageBP int64) *Enemy {
	s.nextEnemyID++
	hp := scaleStat(ec.HP, hpBP)
	return &Enemy{
		ID:            s.nextEnemyID,
		ConfigID:      ec.ID,
		WaveIdx:       waveIdx,
		PathIdx:       pathIdx,
		HP:            hp,
		MaxHP:         hp,
		Dist:          dist,
		Speed:         scaleStat(ec.Speed, speedBP),
		Damage:        scaleStat(ec.Damage, damageBP),
		Reward:        scaleStat(ec.Reward, rewardBP),
		Alive:         true,
		Armor:         ec.Armor,
		MagicResist:   ec.MagicResist,
		Shield:        ec.Shield,
		Flying:        ec.Flying,
		Boss:          ec.Boss,
		HealPerTick:   ec.HealPerTick,
		ImmuneToSlow:  ec.ImmuneToSlow,
		EnragePercent: ec.EnragePercent,
		SplitEnemyID:  ec.SplitEnemyID,
		SplitCount:    ec.SplitCount,
	}
}

// spawnWaves 按波次配置刷怪；无尽模式先按 tick 生成到期波次。
func (s *Simulation) spawnWaves() {
	if normalizeMode(s.cfg.Mode) == ModeEndless {
		s.ensureEndlessWaves()
	}
	for i := range s.waves {
		w := &s.waves[i]
		if s.tick < w.startTick || w.spawned >= w.Count {
			continue
		}
		if w.timer > 0 {
			w.timer--
			continue
		}
		ec, ok := s.cfg.findEnemy(w.EnemyID)
		if !ok {
			continue
		}
		e := s.newEnemy(ec, w.PathIndex, 0, int32(i), w.hpScaleBP, w.speedScaleBP, w.rewardScaleBP, w.damageScaleBP)
		s.enemies = append(s.enemies, e)
		w.spawned++
		w.alive++
		w.timer = w.IntervalTicks
	}
}

// ensureEndlessWaves 生成所有已到开始 tick 的无尽波次。
//
// 波次只依赖 seed、波次号与配置成长系数：同一 seed/配置下客户端与服务端
// 生成的敌人种类、数量、血量/速度/奖励缩放完全一致。
func (s *Simulation) ensureEndlessWaves() {
	if len(s.cfg.Enemies) == 0 {
		return
	}
	interval := s.cfg.EndlessWaveIntervalTicks
	if interval <= 0 {
		interval = 100
	}
	baseCount := s.cfg.EndlessBaseCount
	if baseCount <= 0 {
		baseCount = 5
	}
	countGrowth := s.cfg.EndlessCountGrowth
	if countGrowth <= 0 {
		countGrowth = 1
	}
	spawnInterval := s.cfg.EndlessSpawnIntervalTicks
	if spawnInterval <= 0 {
		spawnInterval = 10
	}
	hpBP := s.cfg.EndlessHPGrowthBP
	if hpBP <= 0 {
		hpBP = 2000
	}
	speedBP := s.cfg.EndlessSpeedGrowthBP
	if speedBP <= 0 {
		speedBP = 500
	}
	rewardBP := s.cfg.EndlessRewardGrowthBP
	if rewardBP <= 0 {
		rewardBP = 1000
	}
	damageBP := s.cfg.EndlessDamageGrowthBP
	if damageBP <= 0 {
		damageBP = 500
	}
	for s.tick >= s.nextEndlessStart {
		w := s.nextEndlessWave
		s.nextEndlessWave++
		// 每个波次用独立的派生种子引入 0/1 的数量抖动，避免污染暴击使用的随机序列；
		// 抖动非负，保证 countGrowth>=1 时波次数量随波次单调不减。
		waveRng := NewRand(s.seed ^ (uint64(w+1) * 0x9E3779B97F4A7C15))
		jitter := int32(waveRng.Intn(2))
		count := baseCount + w*countGrowth + jitter
		if count < 1 {
			count = 1
		}
		enemy := s.cfg.Enemies[int(w%int32(len(s.cfg.Enemies)))]
		pathIdx := int32(0)
		if len(s.paths) > 0 {
			pathIdx = w % int32(len(s.paths))
		}
		s.waves = append(s.waves, runtimeWave{
			WaveConfig: WaveConfig{
				StartTick:     s.nextEndlessStart,
				EnemyID:       enemy.ID,
				Count:         count,
				IntervalTicks: spawnInterval,
				Name:          "endless",
				IsBoss:        (w+1)%10 == 0,
				PathIndex:     pathIdx,
			},
			startTick:     s.nextEndlessStart,
			hpScaleBP:     int64(w) * hpBP,
			speedScaleBP:  int64(w) * speedBP,
			rewardScaleBP: int64(w) * rewardBP,
			damageScaleBP: int64(w) * damageBP,
		})
		s.nextEndlessStart += interval
	}
}

// callWave 提前召唤未开始的波次，按剩余等待时间比例发放有限奖励。
//
// 只允许对尚未开始且配置了 EarlyCallReward 的波次调用；调用后该波次 startTick
// 置为当前 tick，同一 tick 后续的 spawnWaves 立即开始刷怪，重复调用直接忽略。
func (s *Simulation) callWave(waveIdx int32) {
	if normalizeMode(s.cfg.Mode) == ModeEndless {
		return
	}
	if waveIdx < 0 || int(waveIdx) >= len(s.waves) {
		return
	}
	w := &s.waves[waveIdx]
	if s.tick >= w.startTick || w.Count <= 0 {
		return
	}
	remaining := w.startTick - s.tick
	bonus := int64(0)
	if w.EarlyCallReward > 0 && w.StartTick > 0 {
		bonus = w.EarlyCallReward * int64(remaining) / int64(w.StartTick)
	}
	s.gold += bonus
	w.startTick = s.tick
	w.StartTick = s.tick
}

// moveEnemies 推进敌人位置并处理回复/狂暴/控制。
//
// 阶段一旧配置（无减速/眩晕/冰冻/回复/狂暴）下与旧实现逐 tick 等价：
// 直接 Dist += Speed，到达终点扣基地血量并计漏怪。
func (s *Simulation) moveEnemies() {
	for _, e := range s.enemies {
		if !e.Alive {
			continue
		}
		if e.HealPerTick > 0 && e.HP > 0 && e.HP < e.MaxHP {
			e.HP += e.HealPerTick
			if e.HP > e.MaxHP {
				e.HP = e.MaxHP
			}
		}
		if !e.Enraged && e.EnragePercent > 0 && e.MaxHP > 0 && e.HP*100 <= e.MaxHP*int64(e.EnragePercent) {
			e.Enraged = true
		}
		controlled := e.StunRemaining > 0 || e.FreezeRemain > 0
		if !controlled {
			speed := e.Speed
			if e.Enraged {
				speed = speed * 15000 / 10000
			}
			if e.SlowRemaining > 0 {
				speed = speed * int64(100-e.SlowPercent) / 100
			}
			e.Dist += speed
		}
		if e.StunRemaining > 0 {
			e.StunRemaining--
		}
		if e.FreezeRemain > 0 {
			e.FreezeRemain--
		}
		if e.SlowRemaining > 0 {
			e.SlowRemaining--
			if e.SlowRemaining == 0 {
				e.SlowPercent = 0
			}
		}
		if e.Dist >= s.pathTotal(e.PathIdx) {
			e.Alive = false
			s.baseHP -= e.Damage
			if s.baseHP < 0 {
				s.baseHP = 0
			}
			s.leaked++
			s.onEnemyRemoved(e)
		}
	}
}

// onEnemyRemoved 在敌人被击杀或漏怪后更新波次存活计数并结算波次奖励。
func (s *Simulation) onEnemyRemoved(e *Enemy) {
	if e.WaveIdx < 0 || int(e.WaveIdx) >= len(s.waves) {
		return
	}
	w := &s.waves[e.WaveIdx]
	if w.alive > 0 {
		w.alive--
	}
	if !w.rewarded && w.spawned >= w.Count && w.alive == 0 {
		w.rewarded = true
		if w.RewardGold > 0 {
			s.gold += w.RewardGold
		}
	}
}
