// Package store 封装 rank 服务的 Redis ZSet 读写与 key 规则。
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// Entry 是排行榜中的一条记录，rank 为 1 起始名次。
type Entry struct {
	PlayerID int64
	Score    int32
	Rank     int32
}

// Store 基于 Redis ZSet 实现排行榜存储。
//
// 所有榜单分维度存储；玩家总星级榜需要先按赛季+玩家原子更新各关卡最佳星级，
// 再汇总写入总榜。玩家星级进度使用单 key Hash + Lua 更新，避免多 key Lua 在
// Redis Cluster 下跨 slot 失败。
type Store struct {
	rdb redis.UniversalClient
}

// New 创建 Store。
func New(rdb redis.UniversalClient) *Store {
	return &Store{rdb: rdb}
}

// LegacyStageKey 返回单关排行榜旧 key，用于无赛季配置时的向下兼容。
func LegacyStageKey(stageID int32) string {
	return fmt.Sprintf("rank:stage:%d", stageID)
}

// SeasonStageKey 返回赛季关卡榜 key。
func SeasonStageKey(seasonID int64, stageID int32) string {
	return fmt.Sprintf("rank:season:%d:stage:%d", seasonID, stageID)
}

// SeasonTotalStarsKey 返回赛季总星级榜 key。
func SeasonTotalStarsKey(seasonID int64) string {
	return fmt.Sprintf("rank:season:%d:total_stars", seasonID)
}

// SeasonModeKey 返回赛季模式榜 key。
func SeasonModeKey(seasonID int64, mode string) string {
	return fmt.Sprintf("rank:season:%d:mode:%s", seasonID, mode)
}

// seasonBoardsKey 记录赛季实际写入过的榜单维度，结算时据此只快照有数据的榜。
func seasonBoardsKey(seasonID int64) string {
	return fmt.Sprintf("rank:season:%d:boards", seasonID)
}

// seasonPlayerStarsKey 是某玩家在赛季内已获得最佳星级的 Hash（field=stageID, value=stars）。
func seasonPlayerStarsKey(seasonID, playerID int64) string {
	return fmt.Sprintf("rank:season:%d:player:%d:stars", seasonID, playerID)
}

// totalStarsScript 原子更新单关卡最佳星级并返回 {当前总星级, 是否超过总星上限}。
// KEYS[1] 为玩家星级 Hash；ARGV[1] 为 stageID，ARGV[2] 为本次星级，
// ARGV[3] 为总星级上限（<=0 表示不限制）。
//
// 只在本次星级更高且新总星不超过上限时才写入 Hash：若先写入再拒绝，
// 异常星级会永久留在 Hash 中，导致该玩家之后所有正常通关都继续超限而被拒。
var totalStarsScript = redis.NewScript(`
local old = tonumber(redis.call('HGET', KEYS[1], ARGV[1]) or '0')
local cur = tonumber(ARGV[2])
local maxTotal = tonumber(ARGV[3] or '0')
local vals = redis.call('HVALS', KEYS[1])
local sum = 0
for i = 1, #vals do
  sum = sum + tonumber(vals[i])
end
if cur > old then
  local newSum = sum - old + cur
  if maxTotal > 0 and newSum > maxTotal then
    return {sum, 1}
  end
  redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
  sum = newSum
end
return {sum, 0}
`)

// UpsertScore 仅在分数更高时写入 ZSet；Redis 6.2+ 的 ZADD GT 保证并发更新原子。
func (s *Store) UpsertScore(ctx context.Context, key string, playerID int64, score int32) error {
	member := strconv.FormatInt(playerID, 10)
	return s.rdb.ZAddArgs(ctx, key, redis.ZAddArgs{
		GT:      true,
		Members: []redis.Z{{Score: float64(score), Member: member}},
	}).Err()
}

// Top 返回榜单前 limit 名，并填充 1 起始名次。
func (s *Store) Top(ctx context.Context, key string, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = 10
	}
	zs, err := s.rdb.ZRevRangeWithScores(ctx, key, 0, int64(limit-1)).Result()
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(zs))
	for i, z := range zs {
		pid, err := strconv.ParseInt(fmt.Sprint(z.Member), 10, 64)
		if err != nil {
			continue
		}
		entries = append(entries, Entry{PlayerID: pid, Score: int32(z.Score), Rank: int32(i + 1)})
	}
	return entries, nil
}

// Self 查询玩家在榜单中的 1 起始排名与分数；未上榜返回 (0, 0, nil)。
func (s *Store) Self(ctx context.Context, key string, playerID int64) (int32, int32, error) {
	member := strconv.FormatInt(playerID, 10)
	pipe := s.rdb.Pipeline()
	rankCmd := pipe.ZRevRank(ctx, key, member)
	scoreCmd := pipe.ZScore(ctx, key, member)
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return 0, 0, err
	}
	if rankCmd.Err() != nil {
		if errors.Is(rankCmd.Err(), redis.Nil) {
			return 0, 0, nil
		}
		return 0, 0, rankCmd.Err()
	}
	var score int32
	if scoreCmd.Err() == nil {
		score = int32(scoreCmd.Val())
	}
	return int32(rankCmd.Val()) + 1, score, nil
}

// AddTotalStars 更新玩家在赛季内某关卡的最佳星级并返回当前总星级。
//
// 若本次更新会超过 maxTotalStars，则不写入 Hash，返回当前总星级与 exceeded=true，
// 由上层记录异常分数风控而不污染玩家后续正常写入；maxTotalStars<=0 表示不限制。
func (s *Store) AddTotalStars(ctx context.Context, seasonID, playerID int64, stageID int32, stars, maxTotalStars int32) (total int32, exceeded bool, err error) {
	key := seasonPlayerStarsKey(seasonID, playerID)
	vals, err := totalStarsScript.Run(ctx, s.rdb, []string{key},
		strconv.Itoa(int(stageID)), strconv.Itoa(int(stars)), strconv.Itoa(int(maxTotalStars))).Int64Slice()
	if err != nil {
		return 0, false, err
	}
	if len(vals) != 2 {
		return 0, false, fmt.Errorf("unexpected total stars script reply: %v", vals)
	}
	return int32(vals[0]), vals[1] == 1, nil
}

// AddBoard 记录赛季已写入的榜单维度，供结算时扫描快照。
func (s *Store) AddBoard(ctx context.Context, seasonID int64, board string) error {
	return s.rdb.SAdd(ctx, seasonBoardsKey(seasonID), board).Err()
}

// Boards 返回赛季已记录的榜单维度，按字典序稳定输出。
func (s *Store) Boards(ctx context.Context, seasonID int64) ([]string, error) {
	vals, err := s.rdb.SMembers(ctx, seasonBoardsKey(seasonID)).Result()
	if err != nil {
		return nil, err
	}
	sort.Strings(vals)
	return vals, nil
}
