// Package state 负责战斗态在 Redis 中的读写。
package state

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// 战斗状态。
const (
	StatusPending  = "pending"
	StatusSettled  = "settled"
	StatusRejected = "rejected"
)

// BattleState 是存放在 Redis 中的单场战斗状态。
//
// 只保存配置版本号而不是完整 ConfigJSON：
// 关卡配置可达数 KB，50 万在线战斗态全部存完整配置会占用大量 Redis 内存，
// 并增加每次结算的序列化/反序列化开销。结算时按版本从 config 服务读取历史快照。
type BattleState struct {
	BattleID      string `json:"battle_id"`
	PlayerID      int64  `json:"player_id"`
	StageID       int32  `json:"stage_id"`
	Seed          uint64 `json:"seed"`
	ConfigVersion int32  `json:"config_version"`
	// EngineVersion 是开局时基础配置携带的引擎规则版本（零值归一为 1），
	// 阶段二新机制需要按版本审计与后续兼容校验，因此随战斗态一并快照。
	EngineVersion int32 `json:"engine_version,omitempty"`
	// BaseConfigVersion 是基础关卡配置版本（与 ConfigVersion 相同）。
	// 有效配置（叠加塔等级后）不单独落版本，结算按 base 版本 + 塔等级快照重建，
	// 既保证重放一致，又避免把数 KB 的 effective config 写进每个在线战斗态。
	BaseConfigVersion int32 `json:"base_config_version,omitempty"`
	// TowerLevels 是开局时的玩家塔等级快照；缺失（旧战斗态）按全部 1 级处理，
	// 与基础配置等价，兼容上线期间的在途战斗。
	TowerLevels map[int32]int32 `json:"tower_levels,omitempty"`
	// AssistPlayerID/AssistSource 记录本局借用的好友/公会助战来源，仅作审计与回放说明；
	// 实际生效的助战塔等级已合并写入 TowerLevels 快照。
	AssistPlayerID int64  `json:"assist_player_id,omitempty"`
	AssistSource   string `json:"assist_source,omitempty"`
	// BossID/ChallengeID 标记 Boss 挑战归属，结算事件回传供 social 计算伤害。
	BossID      string `json:"boss_id,omitempty"`
	ChallengeID string `json:"challenge_id,omitempty"`
	// ArenaChallengeID/DefenderID 标记竞技场挑战归属；ArenaConfigJSON 保存 arena 服务
	// 锁定的完整有效配置（含防守阵容快照），结算时直接重放，不再依赖关卡配置版本。
	ArenaChallengeID int64  `json:"arena_challenge_id,omitempty"`
	DefenderID       int64  `json:"defender_id,omitempty"`
	ArenaConfigJSON  string `json:"arena_config_json,omitempty"`
	Status           string `json:"status"`
	StartAt          int64  `json:"start_at"` // 开局 Unix 秒，用于结算时间窗口校验
}

// Store 封装战斗态的 Redis 操作。
type Store struct {
	rdb redis.UniversalClient
}

// NewStore 创建 Store。
func NewStore(rdb redis.UniversalClient) *Store {
	return &Store{rdb: rdb}
}

// RDB 返回底层 Redis 客户端，供分布式锁使用。
func (s *Store) RDB() redis.UniversalClient {
	return s.rdb
}

func key(battleID string) string {
	return "battle:" + battleID
}

// Save 保存战斗态。
func (s *Store) Save(ctx context.Context, st *BattleState, ttl time.Duration) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, key(st.BattleID), b, ttl).Err()
}

// Get 读取战斗态。不存在返回 (nil, nil)。
func (s *Store) Get(ctx context.Context, battleID string) (*BattleState, error) {
	b, err := s.rdb.Get(ctx, key(battleID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st BattleState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// SetStatus 更新战斗状态并重置 TTL。调用方需保证在分布式锁内执行。
func (s *Store) SetStatus(ctx context.Context, battleID, status string, ttl time.Duration) error {
	st, err := s.Get(ctx, battleID)
	if err != nil || st == nil {
		return err
	}
	st.Status = status
	return s.Save(ctx, st, ttl)
}
