// Package outbox 实现本地消息表（Transactional Outbox）基础能力。
//
// 解决的问题：业务状态写库成功但事件发布失败时，异步链路会永久丢失事件。
// 做法是先把事件与业务写入同一数据库（或在业务成功后立即写入 outbox），
// 再由后台 relay 轮询并至少一次投递到消息队列；消费者依赖业务幂等键去重。
//
// 多副本部署时 relay 使用 SELECT ... FOR UPDATE SKIP LOCKED 抢占待发送记录，
// 避免多个实例重复发送同一事件；极端情况下仍可能重复投递，由消费端幂等兜底。
package outbox

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ngame/pkg/metrics"
)

// 事件状态。
const (
	StatusPending   = "pending"
	StatusPublished = "published"
)

// Event 是待投递的本地消息表记录。
type Event struct {
	ID      int64  `gorm:"primaryKey;autoIncrement:false"`
	Subject string `gorm:"column:subject;size:128;index"`
	// PartitionKey 是 Kafka 分区键（通常为 player_id），保证单玩家事件顺序。
	PartitionKey string    `gorm:"column:partition_key;size:64"`
	Payload      []byte    `gorm:"column:payload;type:longblob"`
	Status       string    `gorm:"column:status;size:16;index:idx_outbox_status_retry,priority:1"`
	RetryCount   int       `gorm:"column:retry_count"`
	NextRetryAt  time.Time `gorm:"column:next_retry_at;index:idx_outbox_status_retry,priority:2"`
	CreatedAt    time.Time `gorm:"column:created_at"`
	// PublishedAt 使用指针，未发布时为 NULL；time.Time 零值在 MySQL 严格模式下会被拒绝。
	PublishedAt *time.Time `gorm:"column:published_at;index:idx_outbox_published_at"`
}

// TableName 指定表名。
func (Event) TableName() string { return "outbox_event" }

// Store 封装 outbox 表操作。
type Store struct {
	db    *gorm.DB
	table string
}

// NewStore 创建 Store，使用默认表名 outbox_event。
func NewStore(db *gorm.DB) *Store {
	return NewStoreWithTable(db, "")
}

// NewStoreWithTable 创建使用指定表名的 Store；table 为空时回退到 outbox_event。
// table 可以是 Vitess 限定表名（如 "global.outbox_event"），GORM 会按库名.表名生成 SQL。
func NewStoreWithTable(db *gorm.DB, table string) *Store {
	if table == "" {
		table = "outbox_event"
	}
	return &Store{db: db, table: table}
}

// AutoMigrate 自动迁移 outbox 表。
//
// 自定义表名（例如 Vitess 跨 keyspace 的 global.outbox_event）由 SQL 迁移管理，
// 这里不执行 AutoMigrate，避免在错误的默认库中建表。
func (s *Store) AutoMigrate() error {
	if s.table != "outbox_event" {
		return nil
	}
	return s.db.AutoMigrate(&Event{})
}

// Add 写入一条待投递事件。
func (s *Store) Add(ctx context.Context, evt *Event) error {
	if evt.Status == "" {
		evt.Status = StatusPending
	}
	if evt.CreatedAt.IsZero() {
		evt.CreatedAt = time.Now()
	}
	if evt.NextRetryAt.IsZero() {
		evt.NextRetryAt = evt.CreatedAt
	}
	return s.db.WithContext(ctx).Table(s.table).Create(evt).Error
}

// RelayOnce 拉取一批到期事件并投递。
//
// publish(subject, partitionKey, payload) 返回错误时事件保留 pending 并按指数退避延后重试；
// 返回 nil 时标记 published。返回值为本轮成功投递条数。
func (s *Store) RelayOnce(ctx context.Context, publish func(context.Context, string, string, []byte) error, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	batchStart := time.Now()
	defer func() {
		metrics.OutboxBatchDuration.Observe(time.Since(batchStart).Seconds())
	}()
	published := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var events []Event
		now := time.Now()
		err := tx.Table(s.table).
			Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status = ? AND next_retry_at <= ?", StatusPending, now).
			Order("id ASC").
			Limit(limit).
			Find(&events).Error
		if err != nil {
			return err
		}
		for i := range events {
			evt := &events[i]
			if err := publish(ctx, evt.Subject, evt.PartitionKey, evt.Payload); err != nil {
				metrics.OutboxRelayFailedTotal.WithLabelValues(evt.Subject).Inc()
				// 指数退避：1s、2s、4s... 上限 60s，避免下游故障时高频空转
				backoff := time.Duration(1<<min(evt.RetryCount, 6)) * time.Second
				if backoff > 60*time.Second {
					backoff = 60 * time.Second
				}
				if uerr := tx.Table(s.table).
					Where("id = ?", evt.ID).
					Updates(map[string]any{
						"retry_count":   gorm.Expr("retry_count + 1"),
						"next_retry_at": time.Now().Add(backoff),
					}).Error; uerr != nil {
					return uerr
				}
				continue
			}
			if uerr := tx.Table(s.table).
				Where("id = ?", evt.ID).
				Updates(map[string]any{
					"status":       StatusPublished,
					"published_at": time.Now(),
				}).Error; uerr != nil {
				return uerr
			}
			published++
			metrics.OutboxRelayLag.WithLabelValues(evt.Subject).Observe(time.Since(evt.CreatedAt).Seconds())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return published, nil
}

// Run 启动后台 relay 循环，直到 ctx 结束。
// interval<=0 时默认 200ms，batch<=0 时默认 50。
func Run(ctx context.Context, store *Store, publish func(context.Context, string, string, []byte) error, interval time.Duration, batch int, logger *zap.Logger) {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	if batch <= 0 {
		batch = 50
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 本轮满批说明仍有积压，持续排空直到不足一批或 ctx 结束；
				// 仅补跑一次在积压较大时会产生大量空等 poll_interval 的延迟。
				for ctx.Err() == nil {
					n, err := store.RelayOnce(ctx, publish, batch)
					if err != nil {
						if !errors.Is(err, context.Canceled) {
							logger.Warn("outbox relay failed", zap.Error(err))
						}
						break
					}
					if n < batch {
						break
					}
				}
			}
		}
	}()
}
