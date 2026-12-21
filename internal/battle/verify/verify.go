// Package verify 实现战斗结算的校验策略：全量重放、抽样重放与规则校验。
//
// 背景：随着对局量增长，逐场重放成本升高。除了全量重放（full），
// 还支持按 battle_id 稳定抽样重放（sample），未抽中的走轻量规则校验（rule）。
// 规则校验只检查结果字段之间的自洽性与上界，不重放引擎，成本远低于重放。
package verify

import (
	"fmt"
	"strings"

	"ngame/engine"
	"ngame/pkg/risk"
)

// Mode 是校验模式。
type Mode string

const (
	ModeFull   Mode = "full"   // 全量重放比对
	ModeSample Mode = "sample" // 按比例抽样重放，未抽中走规则校验
	ModeRule   Mode = "rule"   // 只做规则校验
)

// ParseMode 解析配置中的模式字符串，未知返回空串由调用方回退默认值。
func ParseMode(s string) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeFull:
		return ModeFull
	case ModeSample:
		return ModeSample
	case ModeRule:
		return ModeRule
	default:
		return ""
	}
}

// Decision 描述对某场战斗采用的实际校验方式。
type Decision struct {
	Mode   Mode
	Replay bool // true 表示需要服务端重放引擎
}

// Decide 根据模式与 battle_id 决定是否重放。
// sample 模式使用稳定哈希抽样，保证同一场战斗结论稳定可复现。
func Decide(mode Mode, battleID string, sampleRate float64) Decision {
	switch mode {
	case ModeFull:
		return Decision{Mode: ModeFull, Replay: true}
	case ModeSample:
		if risk.Sampled(battleID, sampleRate) {
			return Decision{Mode: ModeSample, Replay: true}
		}
		return Decision{Mode: ModeSample, Replay: false}
	default:
		return Decision{Mode: ModeRule, Replay: false}
	}
}

// RuleCheck 对客户端声称的结果做不变量校验。
//
// 所有规则均只依赖关卡配置，用于拦截明显不可能的结果（负血量、超出最大 tick、
// 击杀数超过总怪数、星级与剩余血量不自洽等），同时不执行引擎模拟。
func RuleCheck(cfg engine.Config, claimed engine.Result, actions []engine.Action) error {
	if err := engine.ValidateActions(actions, cfg.MaxTick); err != nil {
		return err
	}

	var totalEnemies int32
	var totalReward int64
	for _, w := range cfg.Waves {
		totalEnemies += w.Count
		for _, e := range cfg.Enemies {
			if e.ID == w.EnemyID {
				totalReward += int64(w.Count) * e.Reward
				break
			}
		}
	}

	if claimed.Ticks < 0 || claimed.Ticks > cfg.MaxTick {
		return fmt.Errorf("rule: ticks %d out of range [0,%d]", claimed.Ticks, cfg.MaxTick)
	}
	if claimed.Stars < 0 || claimed.Stars > 3 {
		return fmt.Errorf("rule: stars %d out of range [0,3]", claimed.Stars)
	}
	if claimed.BaseHP < 0 || claimed.BaseHP > cfg.BaseHP {
		return fmt.Errorf("rule: base_hp %d out of range [0,%d]", claimed.BaseHP, cfg.BaseHP)
	}
	if claimed.Killed < 0 || claimed.Leaked < 0 {
		return fmt.Errorf("rule: negative killed/leaked")
	}
	if claimed.Killed+claimed.Leaked > totalEnemies {
		return fmt.Errorf("rule: killed+leaked %d exceeds total enemies %d", claimed.Killed+claimed.Leaked, totalEnemies)
	}
	// 金币上界：初始金币 + 全部击杀奖励（卖出返还与建造消耗不会超过该上界）
	if claimed.Gold < 0 || claimed.Gold > cfg.StartGold+totalReward {
		return fmt.Errorf("rule: gold %d out of range [0,%d]", claimed.Gold, cfg.StartGold+totalReward)
	}

	if claimed.Won {
		if claimed.BaseHP <= 0 {
			return fmt.Errorf("rule: won battle with base_hp<=0")
		}
		if claimed.Killed+claimed.Leaked != totalEnemies {
			return fmt.Errorf("rule: won battle must account for all enemies")
		}
		// 与引擎 calcStars 相同的阈值，防止星级与血量不自洽
		pct := claimed.BaseHP * 100 / cfg.BaseHP
		expect := int32(1)
		switch {
		case pct >= 90:
			expect = 3
		case pct >= 50:
			expect = 2
		}
		if claimed.Stars != expect {
			return fmt.Errorf("rule: stars %d inconsistent with base_hp %d (expect %d)", claimed.Stars, claimed.BaseHP, expect)
		}
	} else {
		if claimed.Stars != 0 {
			return fmt.Errorf("rule: lost battle must have 0 stars")
		}
		// 引擎只会在基地血量归零或达到 MaxTick 时以失败结束
		if claimed.BaseHP > 0 && claimed.Ticks != cfg.MaxTick {
			return fmt.Errorf("rule: lost battle ended early without base destroyed")
		}
	}
	return nil
}
