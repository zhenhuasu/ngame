package store

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// PushChatRecent 将序列化后的消息追加到频道最近消息列表并裁剪到 maxSize。
func (s *Store) PushChatRecent(ctx context.Context, channel string, guildID int64, payload []byte, maxSize int, ttl time.Duration) error {
	if !s.Enabled() {
		return nil
	}
	key := ChatRecentKey(channel, guildID)
	pipe := s.rdb.Pipeline()
	pipe.RPush(ctx, key, payload)
	pipe.LTrim(ctx, key, int64(-maxSize), -1)
	pipe.Expire(ctx, key, ttl)
	_, err := pipe.Exec(ctx)
	return err
}

// InvalidateChatRecent 删除频道最近消息缓存，下次拉取时回查 MySQL 重建。
func (s *Store) InvalidateChatRecent(ctx context.Context, channel string, guildID int64) error {
	if !s.Enabled() {
		return nil
	}
	return s.rdb.Del(ctx, ChatRecentKey(channel, guildID)).Err()
}

// ReadChatRecent 读取频道最近消息原始 JSON 列表；缓存不存在返回空列表。
func (s *Store) ReadChatRecent(ctx context.Context, channel string, guildID int64) ([]string, error) {
	if !s.Enabled() {
		return nil, nil
	}
	items, err := s.rdb.LRange(ctx, ChatRecentKey(channel, guildID), 0, -1).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	return items, nil
}
