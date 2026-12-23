// Package cache 提供「本地 LRU + Redis + singleflight」两级读缓存。
//
// 高并发读场景下，如果每个请求都直接访问 Redis 或 MySQL，Redis 也会成为瓶颈。
// 本地缓存承担进程内热点读（毫秒级 TTL），Redis 承担跨实例共享缓存，
// singleflight 保证缓存失效瞬间同一 key 只有一个回源请求，防止击穿。
package cache

import (
	"container/list"
	"sync"
	"time"
)

// localShardCount 是本地缓存分片数。
// 热点读分布在不同玩家 key 上，分片后每个请求只锁一个桶，避免全局互斥锁成为 50 万 QPS 瓶颈。
const localShardCount = 64

// Local 是带 TTL 与容量上限的进程内缓存。
//
// 用 []byte 存储序列化结果，便于与 Redis 层共享同一份 JSON 编解码逻辑；
// 容量上限防止高基数 key（如海量玩家）导致进程内存无限增长。
type Local struct {
	shards  []*localCacheShard
	ttl     time.Duration
	nowFunc func() time.Time
}

type localCacheShard struct {
	mu    sync.Mutex
	items map[string]*list.Element
	order *list.List // 队首为最近使用，队尾为最久未使用
	max   int
}

type localEntry struct {
	key       string
	value     []byte
	expiresAt time.Time
}

// NewLocal 创建本地缓存。max<=0 时默认 10000 条，ttl<=0 时默认 1 秒。
// 容量上限按分片均摊，避免每次写入都在全局范围内淘汰。
func NewLocal(max int, ttl time.Duration) *Local {
	if max <= 0 {
		max = 10000
	}
	if ttl <= 0 {
		ttl = time.Second
	}
	shardMax := (max + localShardCount - 1) / localShardCount
	if shardMax < 1 {
		shardMax = 1
	}
	shards := make([]*localCacheShard, localShardCount)
	for i := range shards {
		shards[i] = &localCacheShard{
			items: make(map[string]*list.Element, 32),
			order: list.New(),
			max:   shardMax,
		}
	}
	return &Local{
		shards:  shards,
		ttl:     ttl,
		nowFunc: time.Now,
	}
}

// Get 返回未过期的缓存值；过期条目会被惰性删除。
func (c *Local) Get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	shard := c.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	el, ok := shard.items[key]
	if !ok {
		return nil, false
	}
	ent := el.Value.(*localEntry)
	if c.nowFunc().After(ent.expiresAt) {
		shard.removeElement(el)
		return nil, false
	}
	shard.order.MoveToFront(el)
	return ent.value, true
}

// Set 写入缓存；容量超限时在当前分片内淘汰最久未使用的条目。
func (c *Local) Set(key string, value []byte) {
	if c == nil {
		return
	}
	shard := c.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if el, ok := shard.items[key]; ok {
		ent := el.Value.(*localEntry)
		ent.value = value
		ent.expiresAt = c.nowFunc().Add(c.ttl)
		shard.order.MoveToFront(el)
		return
	}
	el := shard.order.PushFront(&localEntry{
		key:       key,
		value:     value,
		expiresAt: c.nowFunc().Add(c.ttl),
	})
	shard.items[key] = el
	for shard.order.Len() > shard.max {
		shard.removeElement(shard.order.Back())
	}
}

// Delete 删除单个 key。
func (c *Local) Delete(key string) {
	if c == nil {
		return
	}
	shard := c.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if el, ok := shard.items[key]; ok {
		shard.removeElement(el)
	}
}

// shard 按 key 哈希选择分片；空 key 也能稳定映射到同一分片。
func (c *Local) shard(key string) *localCacheShard {
	return c.shards[fnv1a32(key)%localShardCount]
}

// removeElement 在已持锁的前提下移除元素。
func (s *localCacheShard) removeElement(el *list.Element) {
	if el == nil {
		return
	}
	ent := el.Value.(*localEntry)
	delete(s.items, ent.key)
	s.order.Remove(el)
}

// fnv1a32 避免依赖额外哈希库，同时不在热点路径上产生分配。
func fnv1a32(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}
