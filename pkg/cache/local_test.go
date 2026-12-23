package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestLocalShardedCache 验证分片缓存的基本读写、失效与并发安全。
func TestLocalShardedCache(t *testing.T) {
	c := NewLocal(1000, time.Minute)
	c.Set("a", []byte("1"))
	if v, ok := c.Get("a"); !ok || string(v) != "1" {
		t.Fatalf("unexpected get result: ok=%v v=%q", ok, v)
	}
	c.Delete("a")
	if _, ok := c.Get("a"); ok {
		t.Fatal("deleted key should not be found")
	}

	// 多 key 并发写入覆盖所有分片，配合 -race 检查锁使用。
	var wg sync.WaitGroup
	for i := 0; i < 256; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("key:%d", i)
			c.Set(key, []byte(key))
			if _, ok := c.Get(key); !ok {
				t.Errorf("key %s missing", key)
			}
		}(i)
	}
	wg.Wait()
}

// TestLocalCacheExpiry 验证 TTL 过期后惰性删除。
func TestLocalCacheExpiry(t *testing.T) {
	c := NewLocal(100, 20*time.Millisecond)
	c.Set("k", []byte("v"))
	time.Sleep(40 * time.Millisecond)
	if _, ok := c.Get("k"); ok {
		t.Fatal("expired entry should not be returned")
	}
}
