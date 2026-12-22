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

// Local 是带 TTL 与容量上限的进程内缓存。
//
// 用 []byte 存储序列化结果，便于与 Redis 层共享同一份 JSON 编解码逻辑；
// 容量上限防止高基数 key（如海量玩家）导致进程内存无限增长。
type Local struct {
	mu      sync.Mutex
	max     int
	ttl     time.Duration
	items   map[string]*list.Element
	order   *list.List // 队首为最近使用，队尾为最久未使用
	nowFunc func() time.Time
}

type localEntry struct {
	key       string
	value     []byte
	expiresAt time.Time
}

// NewLocal 创建本地缓存。max<=0 时默认 10000 条，ttl<=0 时默认 1 秒。
func NewLocal(max int, ttl time.Duration) *Local {
	if max <= 0 {
		max = 10000
	}
	if ttl <= 0 {
		ttl = time.Second
	}
	return &Local{
		max:     max,
		ttl:     ttl,
		items:   make(map[string]*list.Element),
		order:   list.New(),
		nowFunc: time.Now,
	}
}

// Get 返回未过期的缓存值；过期条目会被惰性删除。
func (c *Local) Get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	ent := el.Value.(*localEntry)
	if c.nowFunc().After(ent.expiresAt) {
		c.removeElement(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return ent.value, true
}

// Set 写入缓存；容量超限时淘汰最久未使用的条目。
func (c *Local) Set(key string, value []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		ent := el.Value.(*localEntry)
		ent.value = value
		ent.expiresAt = c.nowFunc().Add(c.ttl)
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&localEntry{
		key:       key,
		value:     value,
		expiresAt: c.nowFunc().Add(c.ttl),
	})
	c.items[key] = el
	for c.order.Len() > c.max {
		c.removeElement(c.order.Back())
	}
}

// Delete 删除单个 key。
func (c *Local) Delete(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.removeElement(el)
	}
}

// removeElement 在已持锁的前提下移除元素。
func (c *Local) removeElement(el *list.Element) {
	if el == nil {
		return
	}
	ent := el.Value.(*localEntry)
	delete(c.items, ent.key)
	c.order.Remove(el)
}
