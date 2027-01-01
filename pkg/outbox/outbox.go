// Package outbox 实现本地消息表（Transactional Outbox）基础能力。
//
// 解决的问题：业务状态写库成功但事件发布失败时，异步链路会永久丢失事件。
// 做法是先把事件与业务写入同一数据库（或在业务成功后立即写入 outbox），
// 再由后台 relay 轮询并至少一次投递到消息队列；消费者依赖业务幂等键去重。
//
// 默认 relay 采用两阶段模式：
//  1. 短事务抢占待发送记录并写入租约（locked_until/lock_owner）后立即提交；
//  2. 事务外调用 publish，不持有数据库事务与行锁；
//  3. 短事务确认成功（published）或失败退避（清锁、retry_count+1）。
//
// 多副本通过 SELECT ... FOR UPDATE SKIP LOCKED 抢占与租约归属校验避免重复发布；
// 租约过期后可被其他实例接管，极端情况下仍可能重复投递，由消费端幂等兜底。
// 通过 RelayOptions.Legacy 或配置 outbox.two_phase=false 可回滚到旧版单事务路径。
package outbox

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sync"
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

const (
	// defaultLease 是抢占记录后的默认租约时长，需大于单批发布耗时以避免正常发布期间被接管。
	defaultLease = 30 * time.Second
	// defaultConfirmTimeout 是确认/失败/释放锁短事务的超时时间。
	defaultConfirmTimeout = 5 * time.Second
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
	// LockedUntil 是两阶段 relay 的租约到期时间；NULL 或早于当前时间表示可被抢占。
	LockedUntil *time.Time `gorm:"column:locked_until"`
	// LockOwner 记录租约持有者，确认/失败/释放时校验归属，防止租约过期后旧实例覆盖新状态。
	LockOwner string `gorm:"column:lock_owner;size:64;not null;default:''"`
}

// TableName 指定表名。
func (Event) TableName() string { return "outbox_event" }

// RelayOptions 控制 relay 执行模式、租约与并发。
type RelayOptions struct {
	// Owner 是当前实例的租约持有者标识，为空时自动生成。
	Owner string
	// Lease 是抢占记录的租约时长，<=0 时使用默认 30 秒。
	Lease time.Duration
	// Concurrency 是事务外发布的并发 worker 数；同一 partition_key 固定分配到同一 worker 以保序。
	Concurrency int
	// Legacy 为 true 时回退到旧版单事务 relay（配置 outbox.two_phase=false）。
	Legacy bool
}

// DefaultOwner 生成带主机名、进程号与时间戳的实例唯一租约持有者标识，长度截断到列宽 64。
func DefaultOwner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	owner := fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
	if len(owner) > 64 {
		owner = owner[len(owner)-64:]
	}
	return owner
}

// Store 封装 outbox 表操作。
type Store struct {
	db    *gorm.DB
	table string
	// opts 在构造时给出安全默认值，避免并发读写；通过 SetRelayOptions 在启动装配阶段覆盖。
	opts RelayOptions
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
	return &Store{
		db:    db,
		table: table,
		opts: RelayOptions{
			Owner:       DefaultOwner(),
			Lease:       defaultLease,
			Concurrency: 1,
		},
	}
}

// SetRelayOptions 覆盖 relay 执行参数；空 Owner/非正租约/并发数会被规范化到安全默认值。
//
// 需要在启动装配阶段调用，运行期间不做并发修改。
func (s *Store) SetRelayOptions(opts RelayOptions) {
	if opts.Owner == "" {
		opts.Owner = s.opts.Owner
	}
	if opts.Owner == "" {
		opts.Owner = DefaultOwner()
	}
	if len(opts.Owner) > 64 {
		opts.Owner = opts.Owner[len(opts.Owner)-64:]
	}
	if opts.Lease <= 0 {
		opts.Lease = defaultLease
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 1
	}
	s.opts = opts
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
// 返回 nil 时标记 published。返回值为本轮成功确认投递的条数。
// 未配置 Legacy 时走两阶段路径：短事务抢占 → 事务外发布 → 短事务确认。
func (s *Store) RelayOnce(ctx context.Context, publish func(context.Context, string, string, []byte) error, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	batchStart := time.Now()
	defer func() {
		metrics.OutboxBatchDuration.Observe(time.Since(batchStart).Seconds())
	}()
	if s.opts.Legacy {
		return s.relayLegacyOnce(ctx, publish, limit)
	}
	return s.relayTwoPhaseOnce(ctx, publish, limit)
}

// relayLegacyOnce 是旧版单事务 relay，保留用于配置开关回滚兼容。
// 整个发布过程持有事务与行锁，仅建议在排查两阶段路径问题时临时打开。
func (s *Store) relayLegacyOnce(ctx context.Context, publish func(context.Context, string, string, []byte) error, limit int) (int, error) {
	published := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var events []Event
		now := time.Now()
		q := tx.Table(s.table)
		if supportsSkipLocked(tx) {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		err := q.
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
				backoff := retryBackoff(evt.RetryCount)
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

// relayTwoPhaseOnce 执行一轮两阶段 relay。
func (s *Store) relayTwoPhaseOnce(ctx context.Context, publish func(context.Context, string, string, []byte) error, limit int) (int, error) {
	events, err := s.claim(ctx, limit)
	if err != nil {
		return 0, err
	}
	s.refreshBacklog(ctx)
	if len(events) == 0 {
		return 0, nil
	}
	published, perr := s.publishClaimed(ctx, publish, events)
	if ctx.Err() != nil {
		return published, ctx.Err()
	}
	return published, perr
}

// claim 在短事务内抢占一批到期且未被有效租约占用的 pending 记录并写入租约。
//
// MySQL/Vitess 使用 FOR UPDATE SKIP LOCKED 避免多实例等待同一批行；
// SQLite 单测方言不支持该语法，依靠事务串行与条件更新保证不重复抢占。
func (s *Store) claim(ctx context.Context, limit int) ([]Event, error) {
	now := time.Now()
	leaseUntil := now.Add(s.opts.Lease)
	var claimed []Event
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var events []Event
		q := tx.Table(s.table)
		if supportsSkipLocked(tx) {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		if err := q.
			Where("status = ? AND next_retry_at <= ? AND (locked_until IS NULL OR locked_until <= ?)", StatusPending, now, now).
			Order("id ASC").
			Limit(limit).
			Find(&events).Error; err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		ids := make([]int64, len(events))
		for i := range events {
			ids[i] = events[i].ID
		}
		// 条件更新再次校验“未锁定或租约已过期”，防止 SQLite 等无 SKIP LOCKED 方言下并发重叠。
		if err := tx.Table(s.table).
			Where("id IN ? AND status = ? AND (locked_until IS NULL OR locked_until <= ?)", ids, StatusPending, now).
			Updates(map[string]any{
				"locked_until": leaseUntil,
				"lock_owner":   s.opts.Owner,
			}).Error; err != nil {
			return err
		}
		// 只返回本次确实抢到锁的记录（并发下部分行可能已被其他事务占走）。
		return tx.Table(s.table).
			Where("id IN ? AND status = ? AND lock_owner = ? AND locked_until > ?", ids, StatusPending, s.opts.Owner, now).
			Order("id ASC").
			Find(&claimed).Error
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// refreshBacklog 更新 pending 积压数量指标；统计失败不影响 relay 主流程。
func (s *Store) refreshBacklog(ctx context.Context) {
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultConfirmTimeout)
	defer cancel()
	var pending int64
	if err := s.db.WithContext(countCtx).Table(s.table).Where("status = ?", StatusPending).Count(&pending).Error; err == nil {
		metrics.OutboxPendingEvents.Set(float64(pending))
	}
}

// eventResult 保存并发发布时单条事件的确认结果。
type eventResult struct {
	published bool
	err       error
}

// publishClaimed 在事务外发布已抢占事件，并按 partition_key 分片保证同键顺序。
func (s *Store) publishClaimed(ctx context.Context, publish func(context.Context, string, string, []byte) error, events []Event) (int, error) {
	workers := s.opts.Concurrency
	if workers <= 1 || len(events) <= 1 {
		published := 0
		var firstErr error
		for i := range events {
			if ctx.Err() != nil {
				s.releaseEvents(ctx, events[i:])
				break
			}
			ok, err := s.publishEvent(ctx, publish, &events[i])
			if ok {
				published++
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return published, firstErr
	}

	// 按 partition_key 哈希分片：同一玩家的所有事件固定由同一 worker 顺序发布，保持分区顺序。
	shards := make([][]*Event, workers)
	for i := range events {
		evt := &events[i]
		shard := int(partitionHash(evt.PartitionKey)) % workers
		shards[shard] = append(shards[shard], evt)
	}
	results := make([]eventResult, len(events))
	indexByID := make(map[int64]int, len(events))
	for i := range events {
		indexByID[events[i].ID] = i
	}
	var wg sync.WaitGroup
	for _, shard := range shards {
		if len(shard) == 0 {
			continue
		}
		wg.Add(1)
		go func(list []*Event) {
			defer wg.Done()
			for j, evt := range list {
				if ctx.Err() != nil {
					s.releaseEvents(ctx, toEvents(list[j:]))
					return
				}
				ok, err := s.publishEvent(ctx, publish, evt)
				results[indexByID[evt.ID]] = eventResult{published: ok, err: err}
			}
		}(shard)
	}
	wg.Wait()
	published := 0
	var firstErr error
	for _, r := range results {
		if r.published {
			published++
		}
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	return published, firstErr
}

// partitionHash 计算分区键哈希，空分区键退化为 0 集中到同一分片保持顺序。
func partitionHash(key string) uint32 {
	if key == "" {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32()
}

// toEvents 把指针切片转为值切片，供 releaseEvents 使用。
func toEvents(list []*Event) []Event {
	out := make([]Event, 0, len(list))
	for _, e := range list {
		out = append(out, *e)
	}
	return out
}

// publishEvent 在事务外发布单条事件，并用独立短事务确认成功或记录失败退避。
//
// 确认使用 context.WithoutCancel：发布已经成功后，即使请求/进程 ctx 被取消也必须尽量落库，
// 避免事件因未确认而被重复发布（虽然消费端幂等可兜底，但会增加无谓重复）。
func (s *Store) publishEvent(ctx context.Context, publish func(context.Context, string, string, []byte) error, evt *Event) (bool, error) {
	pubErr := publish(ctx, evt.Subject, evt.PartitionKey, evt.Payload)
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultConfirmTimeout)
	defer cancel()

	if pubErr != nil {
		if ctx.Err() != nil {
			// 进程退出/请求取消导致发布中止：仅释放租约不增加重试计数，下次可立即重试。
			return false, s.releaseOne(confirmCtx, evt)
		}
		metrics.OutboxRelayFailedTotal.WithLabelValues(evt.Subject).Inc()
		return false, s.markFailed(confirmCtx, evt)
	}

	affected, err := s.markPublished(confirmCtx, evt)
	if err != nil {
		// 确认写失败时保留锁到租约过期后重投，依赖至少一次 + 消费幂等。
		return false, err
	}
	if affected == 0 {
		// 租约已过期且被其他实例接管/已发布：放弃覆盖，计数不计入本轮成功确认。
		return false, nil
	}
	metrics.OutboxRelayLag.WithLabelValues(evt.Subject).Observe(time.Since(evt.CreatedAt).Seconds())
	return true, nil
}

// markPublished 在短事务中把事件标记为已发布并清除租约；仅锁归属匹配时生效。
func (s *Store) markPublished(ctx context.Context, evt *Event) (int64, error) {
	res := s.db.WithContext(ctx).Table(s.table).
		Where("id = ? AND status = ? AND lock_owner = ?", evt.ID, StatusPending, s.opts.Owner).
		Updates(map[string]any{
			"status":       StatusPublished,
			"published_at": time.Now(),
			"locked_until": nil,
			"lock_owner":   "",
		})
	return res.RowsAffected, res.Error
}

// markFailed 递增重试次数、计算指数退避并清除租约。
func (s *Store) markFailed(ctx context.Context, evt *Event) error {
	backoff := retryBackoff(evt.RetryCount)
	return s.db.WithContext(ctx).Table(s.table).
		Where("id = ? AND status = ? AND lock_owner = ?", evt.ID, StatusPending, s.opts.Owner).
		Updates(map[string]any{
			"retry_count":   gorm.Expr("retry_count + 1"),
			"next_retry_at": time.Now().Add(backoff),
			"locked_until":  nil,
			"lock_owner":    "",
		}).Error
}

// releaseOne 释放单条事件租约（不增加重试次数）。
func (s *Store) releaseOne(ctx context.Context, evt *Event) error {
	return s.releaseEvents(ctx, []Event{*evt})
}

// releaseEvents 释放尚未处理事件的租约，便于进程重启/取消后立即重试。
func (s *Store) releaseEvents(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	ids := make([]int64, len(events))
	for i := range events {
		ids[i] = events[i].ID
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultConfirmTimeout)
	defer cancel()
	return s.db.WithContext(releaseCtx).Table(s.table).
		Where("id IN ? AND status = ? AND lock_owner = ?", ids, StatusPending, s.opts.Owner).
		Updates(map[string]any{
			"locked_until": nil,
			"lock_owner":   "",
		}).Error
}

// retryBackoff 计算失败重试退避：1s、2s、4s... 上限 60s，避免下游故障时高频空转。
func retryBackoff(retryCount int) time.Duration {
	if retryCount < 0 {
		retryCount = 0
	}
	backoff := time.Duration(1<<min(retryCount, 6)) * time.Second
	if backoff > 60*time.Second {
		backoff = 60 * time.Second
	}
	return backoff
}

// supportsSkipLocked 判断当前数据库方言是否支持 FOR UPDATE SKIP LOCKED。
// MySQL/Vitess 支持；SQLite 单测方言不支持，需依赖事务与条件更新防重。
func supportsSkipLocked(tx *gorm.DB) bool {
	return tx.Dialector != nil && tx.Dialector.Name() == "mysql"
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
