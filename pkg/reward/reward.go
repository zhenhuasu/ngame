// Package reward 定义跨服务共享的奖励配置结构与解析校验逻辑。
//
// 关卡首通奖励、星级宝箱、商店商品与道具效果都使用同一份 JSON 结构，
// 统一解析可以避免各服务对字段名、负数或空配置理解不一致。
package reward

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Item 描述一项道具奖励，字段与 proto 中的 ItemReward 保持一一对应。
type Item struct {
	ItemID int32 `json:"item_id"`
	Count  int64 `json:"count"`
}

// Reward 是一组奖励内容。字段使用 omitempty 以便与服务端下发的 JSON 兼容。
type Reward struct {
	Gold    int64  `json:"gold,omitempty"`
	Diamond int64  `json:"diamond,omitempty"`
	Exp     int64  `json:"exp,omitempty"`
	Items   []Item `json:"items,omitempty"`
}

// Parse 解析奖励 JSON，并校验金额与道具数量非负。
//
// 空字符串视为空奖励，便于可选奖励配置；非法 JSON 或负数直接报错，
// 避免错误配置被当作“零奖励”静默发放。
func Parse(raw string) (*Reward, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &Reward{}, nil
	}
	var r Reward
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, fmt.Errorf("parse reward: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// ParseMap 解析“档位 → 奖励”的 JSON 映射（如星级宝箱 {"stars_3":{...}}）。
func ParseMap(raw string) (map[string]*Reward, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]*Reward{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("parse reward map: %w", err)
	}
	out := make(map[string]*Reward, len(m))
	for key, value := range m {
		r, err := Parse(string(value))
		if err != nil {
			return nil, fmt.Errorf("reward %s: %w", key, err)
		}
		out[key] = r
	}
	return out, nil
}

// Validate 校验奖励数值合法，防止负数奖励导致扣款或异常加值。
func (r *Reward) Validate() error {
	if r.Gold < 0 || r.Diamond < 0 || r.Exp < 0 {
		return fmt.Errorf("reward amounts must be non-negative")
	}
	for _, it := range r.Items {
		if it.ItemID <= 0 || it.Count <= 0 {
			return fmt.Errorf("reward item must have positive item_id and count")
		}
	}
	return nil
}

// IsEmpty 判断奖励是否不含任何内容。
func (r *Reward) IsEmpty() bool {
	return r == nil || (r.Gold == 0 && r.Diamond == 0 && r.Exp == 0 && len(r.Items) == 0)
}

// Scale 返回按数量倍数放大后的奖励，用于一次使用多个同类道具。
func (r *Reward) Scale(n int64) *Reward {
	if r == nil || n <= 0 {
		return &Reward{}
	}
	out := &Reward{
		Gold:    r.Gold * n,
		Diamond: r.Diamond * n,
		Exp:     r.Exp * n,
		Items:   make([]Item, 0, len(r.Items)),
	}
	for _, it := range r.Items {
		out.Items = append(out.Items, Item{ItemID: it.ItemID, Count: it.Count * n})
	}
	return out
}
