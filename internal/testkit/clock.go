package testkit

import (
	"sync"
	"time"
)

// Clock 是可并发安全调整的测试时钟，供服务测试注入 now 函数。
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock 创建固定初始时间的测试时钟。
func NewClock(now time.Time) *Clock {
	return &Clock{now: now}
}

// Now 返回当前测试时间，可直接赋给服务的 now 钩子。
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set 设置当前测试时间。
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// Advance 将测试时间向前推进 d。
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}
