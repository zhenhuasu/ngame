package testkit

import "sync"

// CallError 是可并发安全注入错误的 fake 下游 gRPC 客户端基类。
//
// 各服务测试的 fake 客户端（钱包/玩家/配置/战斗等）都需要“正常返回 + 指定错误”切换；
// 新服务测试可直接内嵌 CallError 复用 Err/SetErr，避免重复声明互斥锁与错误字段。
// 存量服务的 fake 客户端在本轮只迁移共享基础设施（SQLite/Redis/时钟），后续改动时逐步迁移。
type CallError struct {
	mu  sync.RWMutex
	err error
}

// SetErr 设置 fake 客户端下一次及之后调用返回的错误；传 nil 恢复正常。
func (c *CallError) SetErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

// Err 返回当前注入的错误，供 fake 方法在入口处统一返回。
func (c *CallError) Err() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.err
}
