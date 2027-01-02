package store

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// BossStateTTLSeconds 是 Boss HP 快照与伤害排行的缓存 TTL（7 天），
// 超过活动周期后自动淘汰，DB 始终保存 HP 快照作为权威兜底。
const BossStateTTLSeconds = 7 * 24 * 3600

// BossRankEntry 是 Boss 伤害排行中的一条记录。
type BossRankEntry struct {
	PlayerID int64
	Damage   int64
}

// newBossLua 构造 Boss HP 快照与排行更新的 Lua 脚本。
//
// 脚本参数：KEYS[1]=HP key，KEYS[2]=排行 ZSet；ARGV[1]=新的 HP，ARGV[2]=本次伤害，
// ARGV[3]=TTL 秒，ARGV[4]=玩家 ID。HP 只允许下调，避免乱序/重试把血量回写变大；
// ZINCRBY 与 SET 在同一脚本内执行避免半更新。
func newBossLua() *redis.Script {
	return redis.NewScript(`
local newhp = tonumber(ARGV[1])
local cur = redis.call('GET', KEYS[1])
local hp = newhp
if cur then
  local curNum = tonumber(cur)
  if curNum and curNum < newhp then hp = curNum end
end
redis.call('SET', KEYS[1], tostring(hp), 'EX', ARGV[3])
if tonumber(ARGV[2]) > 0 then
  redis.call('ZINCRBY', KEYS[2], ARGV[2], ARGV[4])
  redis.call('EXPIRE', KEYS[2], ARGV[3])
end
return hp
`)
}

// bossUpdateScript 是进程内复用的脚本对象，避免每次调用重复计算 SHA。
var bossUpdateScript = newBossLua()

// UpdateBossDamage 原子同步 Boss HP 快照与玩家累计伤害排行。
func (s *Store) UpdateBossDamage(ctx context.Context, bossID string, playerID, damage, hp int64, ttlSeconds int) error {
	if !s.Enabled() {
		return nil
	}
	keys := []string{BossHPKey(bossID), BossRankKey(bossID)}
	return bossUpdateScript.Run(ctx, s.rdb, keys, hp, damage, ttlSeconds, strconv.FormatInt(playerID, 10)).Err()
}

// ListBossRank 读取 Boss 伤害排行（按累计伤害倒序）；无数据返回空切片。
func (s *Store) ListBossRank(ctx context.Context, bossID string, limit int) ([]BossRankEntry, error) {
	if !s.Enabled() {
		return nil, nil
	}
	zs, err := s.rdb.ZRevRangeWithScores(ctx, BossRankKey(bossID), 0, int64(limit-1)).Result()
	if err != nil {
		return nil, err
	}
	out := make([]BossRankEntry, 0, len(zs))
	for _, z := range zs {
		playerID, _ := strconv.ParseInt(fmt.Sprint(z.Member), 10, 64)
		out = append(out, BossRankEntry{PlayerID: playerID, Damage: int64(z.Score)})
	}
	return out, nil
}

// BossHP 读取 Redis 中的 Boss HP 快照；key 缺失或未启用返回 found=false。
func (s *Store) BossHP(ctx context.Context, bossID string) (int64, bool, error) {
	if !s.Enabled() {
		return 0, false, nil
	}
	raw, err := s.rdb.Get(ctx, BossHPKey(bossID)).Result()
	if err != nil {
		return 0, false, err
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// AcquireBossSettleLock 获取 Boss 结算互斥锁；未启用 Redis 时直接放行。
func (s *Store) AcquireBossSettleLock(ctx context.Context, bossID string, ttl time.Duration) (func(), bool, error) {
	return s.AcquireLock(ctx, BossSettleLockKey(bossID), ttl)
}
