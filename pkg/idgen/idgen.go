// Package idgen 提供雪花算法 ID 生成器。
package idgen

import (
	"sync"
	"time"
)

const (
	epoch    int64 = 1700000000000 // 自定义纪元，缩短 ID 位数
	nodeBits       = 10
	stepBits       = 12
	nodeMax        = -1 ^ (-1 << nodeBits)
	stepMask       = -1 ^ (-1 << stepBits)
)

// Snowflake 是并发安全的雪花 ID 生成器。
type Snowflake struct {
	mu     sync.Mutex
	lastMs int64
	node   int64
	step   int64
}

// NewSnowflake 创建生成器。node 为机器/实例编号，取值 [0, 1023]。
func NewSnowflake(node int64) *Snowflake {
	if node < 0 || node > nodeMax {
		node = 0
	}
	return &Snowflake{node: node}
}

// Next 生成下一个 ID。
//
// 对时钟回拨做保守处理：若当前时间早于上次时间，则沿用上次时间，
// 保证 ID 单调不回退（宁可短暂重复时间片也不产生乱序 ID）。
func (s *Snowflake) Next() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UnixMilli()
	if now < s.lastMs {
		now = s.lastMs
	}
	if now == s.lastMs {
		s.step = (s.step + 1) & stepMask
		if s.step == 0 {
			// 当前毫秒序列用尽，自旋等待下一毫秒
			for now <= s.lastMs {
				now = time.Now().UnixMilli()
			}
		}
	} else {
		s.step = 0
	}
	s.lastMs = now
	return ((now - epoch) << (nodeBits + stepBits)) | (s.node << stepBits) | s.step
}
