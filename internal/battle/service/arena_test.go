package service

import (
	"context"
	"encoding/json"
	"testing"

	battlev1 "ngame/api/gen/go/battle/v1"
	"ngame/engine"
	"ngame/pkg/event"
)

// arenaSettleTestConfig 构造用于 battle 结算测试的最小竞技场配置：
// 进攻方可部署兵种并释放技能拆塔，最终摧毁基地获胜。
func arenaSettleTestConfig() engine.Config {
	return engine.Config{
		Version:       1,
		EngineVersion: engine.EngineVersionMechanics,
		Mode:          engine.ModeArena,
		StageID:       9001,
		TickMS:        100,
		MaxTick:       200,
		BaseHP:        60,
		StartGold:     100,
		Path: []engine.Point{
			{X: 0, Y: 500 * engine.Scale},
			{X: 2000 * engine.Scale, Y: 500 * engine.Scale},
		},
		Slots: []engine.Point{
			{X: 1000 * engine.Scale, Y: 500 * engine.Scale},
		},
		Towers: []engine.TowerConfig{
			{ID: 1, Cost: 100, Range: 300 * engine.Scale, Damage: 10, IntervalTicks: 5, MaxLevel: 10},
		},
		Enemies: []engine.EnemyConfig{
			{ID: 1, HP: 30, Speed: 50 * engine.Scale, Damage: 30},
		},
		Skills: []engine.SkillConfig{
			{ID: 1, Name: "陨石", GoldCost: 10, CooldownTicks: 20, Damage: 50, Radius: 300 * engine.Scale, TargetMode: engine.SkillTargetPoint},
			{ID: 2, Name: "箭雨", CooldownTicks: 30, Damage: 5},
		},
		Arena: &engine.ArenaConfig{
			DefenderTowers: []engine.ArenaTowerConfig{{SlotID: 0, TowerID: 1, Level: 2}},
			AttackerUnits: []engine.ArenaUnitConfig{
				{EnemyID: 1, Cost: 20, CooldownTicks: 5, MaxAlive: 3, TowerDamage: 10, AttackIntervalTicks: 5, AttackRange: 300 * engine.Scale},
			},
			AttackerSkills:  []int32{1},
			DefenderSkills:  []int32{2},
			TowerHPBase:     40,
			TowerHPPerLevel: 10,
		},
	}
}

// resultToPB 将引擎结果转换为结算请求的 claimed_result。
func resultToPB(r engine.Result) *battlev1.Result {
	return &battlev1.Result{
		Won: r.Won, Stars: r.Stars, Killed: r.Killed, Leaked: r.Leaked,
		BaseHp: r.BaseHP, Ticks: r.Ticks, Gold: r.Gold,
		DestroyedTowers: r.DestroyedTowers, DefenseBaseHp: r.DefenseBaseHP,
	}
}

// decodeArenaEvents 提取发布事件中指定 subject 的原始载荷。
func decodeArenaEvents(t *testing.T, br *fakeBroker, subject string) []event.ArenaChallengeSettled {
	t.Helper()
	var out []event.ArenaChallengeSettled
	for _, e := range br.events {
		if e.subject != subject {
			continue
		}
		var evt event.ArenaChallengeSettled
		if err := json.Unmarshal(e.data, &evt); err != nil {
			t.Fatalf("decode %s event: %v", subject, err)
		}
		out = append(out, evt)
	}
	return out
}

// TestStartArenaValidationAndState 验证 StartArena 校验 mode/配置并锁定配置与挑战上下文。
func TestStartArenaValidationAndState(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newStartTestService(t, nil)

	// 非 arena 配置被拒绝。
	plain := engine.DefaultStage()
	plainJSON, _ := json.Marshal(plain)
	if _, err := svc.StartArena(ctx, &battlev1.StartArenaRequest{
		PlayerId: 1001, ArenaChallengeId: 88, Seed: 7, ConfigVersion: 1, ConfigJson: string(plainJSON),
	}); err == nil {
		t.Fatalf("non-arena config should be rejected")
	}
	// 缺少必填字段被拒绝。
	cfgJSON, _ := json.Marshal(arenaSettleTestConfig())
	if _, err := svc.StartArena(ctx, &battlev1.StartArenaRequest{
		PlayerId: 1001, ConfigJson: string(cfgJSON),
	}); err == nil {
		t.Fatalf("missing arena_challenge_id should be rejected")
	}

	reply, err := svc.StartArena(ctx, &battlev1.StartArenaRequest{
		PlayerId: 1001, ArenaChallengeId: 88, DefenderId: 1002, Seed: 7, ConfigVersion: 3, ConfigJson: string(cfgJSON),
	})
	if err != nil {
		t.Fatalf("start arena: %v", err)
	}
	if reply.GetBattleId() == "" || reply.GetSeed() != 7 || reply.GetEngineVersion() != engine.EngineVersionMechanics ||
		reply.GetConfigVersion() != 3 || reply.GetConfigJson() == "" {
		t.Fatalf("start arena reply unexpected: %+v", reply)
	}
	// 战斗态锁定挑战/防守方上下文与有效配置，且不依赖关卡配置回查。
	st, err := svc.store.Get(ctx, reply.GetBattleId())
	if err != nil || st == nil {
		t.Fatalf("load arena state: %+v err=%v", st, err)
	}
	if st.ArenaChallengeID != 88 || st.DefenderID != 1002 || st.ArenaConfigJSON == "" || st.Seed != 7 ||
		st.EngineVersion != engine.EngineVersionMechanics {
		t.Fatalf("arena state unexpected: %+v", st)
	}
}

// TestArenaSettleForcesFullReplayAndPublishesDedicatedEvent 验证竞技场结算即使配置为 rule 降级也强制完整重放，
// 只发布 arena.challenge_settled（不解发普通战斗事件），拒绝时同样通知 arena 收敛状态。
func TestArenaSettleForcesFullReplayAndPublishesDedicatedEvent(t *testing.T) {
	ctx := context.Background()
	svc, br, _ := newStartTestService(t, nil)
	// 全局校验配置为 rule（普通战斗可跳过重放）；竞技场必须覆盖为 full。
	if svc.cfg.VerifyMode != "rule" {
		t.Fatalf("test setup wants rule verify mode, got %q", svc.cfg.VerifyMode)
	}
	cfg := arenaSettleTestConfig()
	cfgJSON, _ := json.Marshal(cfg)
	actions := []engine.Action{
		{Tick: 0, Type: engine.ActionSkill, Param: 1, TargetX: 1000 * engine.Scale, TargetY: 500 * engine.Scale},
		{Tick: 0, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 6, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 12, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
		{Tick: 18, Type: engine.ActionDeploy, Param: 1, SlotID: 0},
	}
	actual := engine.Run(42, cfg, actions)
	if !actual.Won || actual.DestroyedTowers == 0 || actual.DefenseBaseHP != 0 {
		t.Fatalf("expected arena win result, got %+v", actual)
	}
	actionPB := make([]*battlev1.Action, 0, len(actions))
	for _, a := range actions {
		actionPB = append(actionPB, &battlev1.Action{
			Tick: a.Tick, Type: a.Type, SlotId: a.SlotID, Param: a.Param,
			TargetX: a.TargetX, TargetY: a.TargetY,
		})
	}

	// 诚实结算：完整重放一致，返回竞技场摘要并发布 Verified=true 的专用事件。
	start1, err := svc.StartArena(ctx, &battlev1.StartArenaRequest{
		PlayerId: 1001, ArenaChallengeId: 501, DefenderId: 1002, Seed: 42, ConfigVersion: 1, ConfigJson: string(cfgJSON),
	})
	if err != nil {
		t.Fatalf("start arena battle: %v", err)
	}
	settleState(t, svc, start1.GetBattleId())
	settled, err := svc.Settle(ctx, &battlev1.SettleRequest{
		BattleId: start1.GetBattleId(), PlayerId: 1001, Actions: actionPB, ClaimedResult: resultToPB(actual),
	})
	if err != nil || !settled.GetVerified() || !settled.GetWon() ||
		settled.GetDestroyedTowers() != actual.DestroyedTowers || settled.GetDefenseBaseHp() != actual.DefenseBaseHP {
		t.Fatalf("arena settle unexpected: %+v err=%v", settled, err)
	}
	arenaEvents := decodeArenaEvents(t, br, event.SubjectArenaChallengeSettled)
	if len(arenaEvents) != 1 {
		t.Fatalf("want 1 arena event got %d", len(arenaEvents))
	}
	evt := arenaEvents[0]
	if !evt.Verified || evt.ChallengeID != 501 || evt.BattleID != start1.GetBattleId() ||
		evt.AttackerID != 1001 || evt.DefenderID != 1002 || !evt.Won ||
		evt.DestroyedTowers != actual.DestroyedTowers || evt.DefenseBaseHP != 0 || evt.Ticks != actual.Ticks {
		t.Fatalf("arena event unexpected: %+v", evt)
	}
	// 竞技场不得触发普通 battle.settled（否则会错误发放关卡奖励/任务进度）。
	for _, e := range br.events {
		if e.subject == event.SubjectBattleSettled {
			t.Fatalf("arena settle must not publish battle.settled: %+v", e)
		}
	}

	// 篡改结果：rule 模式下本可跳过重放，但竞技场强制完整重放必须拒绝，并发布 Verified=false 通知 arena。
	start2, err := svc.StartArena(ctx, &battlev1.StartArenaRequest{
		PlayerId: 1001, ArenaChallengeId: 502, DefenderId: 1002, Seed: 42, ConfigVersion: 1, ConfigJson: string(cfgJSON),
	})
	if err != nil {
		t.Fatalf("start arena battle 2: %v", err)
	}
	settleState(t, svc, start2.GetBattleId())
	tampered := actual
	tampered.Ticks++
	rejected, err := svc.Settle(ctx, &battlev1.SettleRequest{
		BattleId: start2.GetBattleId(), PlayerId: 1001, Actions: actionPB, ClaimedResult: resultToPB(tampered),
	})
	if err != nil {
		t.Fatalf("tampered settle should return success response with verified=false, err=%v", err)
	}
	if rejected.GetVerified() {
		t.Fatalf("arena tampered result should be rejected by forced full replay: %+v", rejected)
	}
	arenaEvents = decodeArenaEvents(t, br, event.SubjectArenaChallengeSettled)
	if len(arenaEvents) != 2 {
		t.Fatalf("want 2 arena events got %d", len(arenaEvents))
	}
	rejectEvt := arenaEvents[1]
	if rejectEvt.Verified || rejectEvt.ChallengeID != 502 || rejectEvt.BattleID != start2.GetBattleId() ||
		rejectEvt.Reason == "" || rejectEvt.Won {
		t.Fatalf("rejected arena event unexpected: %+v", rejectEvt)
	}
	for _, e := range br.events {
		if e.subject == event.SubjectBattleSettled {
			t.Fatalf("rejected arena settle must not publish battle.settled: %+v", e)
		}
	}
}
