package outbox

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// BenchmarkOutboxRelayBatch 测量两阶段 relay 单批处理开销（抢占 → 发布 → 确认）。
//
// 每个子基准预置 500 条 pending 事件，每轮仅重置状态（不计时）后运行一次 RelayOnce，
// 覆盖典型的批量拉取/确认路径；publish 使用无副作用 noop 以隔离下游网络耗时。
func BenchmarkOutboxRelayBatch(b *testing.B) {
	for _, size := range []int{10, 100} {
		size := size
		b.Run(fmt.Sprintf("batch_%d", size), func(b *testing.B) {
			store, db := newOutboxTestStore(b, RelayOptions{
				Owner:       "bench-owner",
				Lease:       30 * time.Second,
				Concurrency: 1,
			})
			ctx := context.Background()
			for i := 1; i <= 500; i++ {
				addTestEvent(b, store, int64(i), fmt.Sprintf("p%d", i%10))
			}
			publish := func(context.Context, string, string, []byte) error { return nil }

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if err := db.Exec(
					"UPDATE outbox_event SET status = ?, published_at = NULL, locked_until = NULL, lock_owner = '', retry_count = 0, next_retry_at = ?",
					StatusPending, time.Now().Add(-time.Second),
				).Error; err != nil {
					b.Fatalf("reset outbox events: %v", err)
				}
				b.StartTimer()
				n, err := store.RelayOnce(ctx, publish, size)
				if err != nil {
					b.Fatalf("relay once: %v", err)
				}
				if n != size {
					b.Fatalf("relay processed %d events, want %d", n, size)
				}
			}
		})
	}
}
