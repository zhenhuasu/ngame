// Package clickhouse 封装分析库 ClickHouse 的批量异步写入。
//
// 分析数据（战斗记录、风控事件）允许最终一致，主链路只负责把事件投递到消息队列，
// 由 analytics 服务消费后批量写入 ClickHouse。批量刷新失败只记录日志并丢弃该批，
// 避免分析库异常反压游戏核心结算链路。
package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"go.uber.org/zap"

	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

// ErrQueueFull 表示本地异步队列已满，当前分析数据被丢弃。
// 分析数据允许最终一致且可丢弃，绝不能因 ClickHouse 异常反压消息消费导致核心链路阻塞。
var ErrQueueFull = errors.New("clickhouse queue full")

// BattleRecord 对应 ClickHouse battle_record 表的一行。
type BattleRecord struct {
	ID          int64
	BattleID    string
	PlayerID    int64
	StageID     int32
	Seed        uint64
	ActionsJSON string
	ResultJSON  string
	Verified    bool
	VerifyMode  string
	CreatedAt   time.Time
}

// RiskEvent 对应 ClickHouse risk_event 表的一行。
type RiskEvent struct {
	ID        int64
	EventType string
	PlayerID  int64
	BattleID  string
	Severity  string
	Detail    string
	CreatedAt time.Time
}

// Client 管理 ClickHouse 连接与两个异步批量写入队列。
type Client struct {
	conn   ch.Conn
	logger *zap.Logger

	batchSize     int
	flushInterval time.Duration
	battleCh      chan BattleRecord
	riskCh        chan RiskEvent

	wg      sync.WaitGroup
	closed  sync.Once
	dropped atomic.Int64
}

// Open 按配置建立 ClickHouse 连接。
//
// enabled=false 时返回 (nil, nil)，调用方据此跳过分析写入，本地开发无需启动 ClickHouse。
func Open(cfg config.ClickHouseConfig, logger *zap.Logger) (*Client, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	addrs := normalizeAddrs(cfg.Addrs)
	if len(addrs) == 0 {
		return nil, fmt.Errorf("clickhouse.addrs required when enabled")
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	conn, err := ch.Open(&ch.Options{
		Addr: addrs,
		Auth: ch.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		DialTimeout:     5 * time.Second,
		MaxOpenConns:    10,
		MaxIdleConns:    5,
		ConnMaxLifetime: time.Hour,
	})
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Ping(pingCtx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ping clickhouse: %w", err)
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 500
	}
	flushInterval := time.Duration(cfg.FlushIntervalMs) * time.Millisecond
	if flushInterval <= 0 {
		flushInterval = time.Second
	}
	return &Client{
		conn:          conn,
		logger:        logger,
		batchSize:     batchSize,
		flushInterval: flushInterval,
		battleCh:      make(chan BattleRecord, batchSize*4),
		riskCh:        make(chan RiskEvent, batchSize*4),
	}, nil
}

// Start 启动两个表的批量刷新协程，随 ctx 结束做最后一次 flush。
func (c *Client) Start(ctx context.Context) {
	if c == nil {
		return
	}
	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		c.runBattle(ctx)
	}()
	go func() {
		defer c.wg.Done()
		c.runRisk(ctx)
	}()
}

// AddBattleRecord 把一条战斗记录非阻塞放入异步队列；队列满时丢弃并返回 ErrQueueFull。
// 调用方消费消息时遇到 ErrQueueFull 应直接确认消息而不是重试，避免阻塞整个分区。
func (c *Client) AddBattleRecord(ctx context.Context, row BattleRecord) error {
	if c == nil {
		return nil
	}
	select {
	case c.battleCh <- row:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
		c.warnDrop("battle_record")
		return ErrQueueFull
	}
}

// AddRiskEvent 把一条风控事件非阻塞放入异步队列；队列满时丢弃并返回 ErrQueueFull。
func (c *Client) AddRiskEvent(ctx context.Context, row RiskEvent) error {
	if c == nil {
		return nil
	}
	select {
	case c.riskCh <- row:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
		c.warnDrop("risk_event")
		return ErrQueueFull
	}
}

// normalizeAddrs 过滤配置展开后产生的空地址，避免把空字符串传给 ClickHouse 驱动。
func normalizeAddrs(addrs []string) []string {
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		if addr != "" {
			out = append(out, addr)
		}
	}
	return out
}

// warnDrop 累计丢弃行数并限频打印日志，避免 ClickHouse 故障时日志风暴。
// 同时通过指标暴露丢弃速度，供告警及时发现分析链路容量不足。
func (c *Client) warnDrop(kind string) {
	n := c.dropped.Add(1)
	metrics.ClickHouseRowsTotal.WithLabelValues(kind, "dropped").Inc()
	if n == 1 || n%1000 == 0 {
		c.logger.Warn("clickhouse queue full, dropping analytics rows",
			zap.String("kind", kind), zap.Int64("dropped_total", n))
	}
}

// Wait 等待后台 flush 协程退出，应在取消 Start 的 ctx 后调用。
func (c *Client) Wait() {
	if c == nil {
		return
	}
	c.wg.Wait()
}

// Close 关闭连接，重复调用安全。
func (c *Client) Close() {
	if c == nil {
		return
	}
	c.closed.Do(func() {
		if err := c.conn.Close(); err != nil {
			c.logger.Warn("close clickhouse", zap.Error(err))
		}
	})
}

func (c *Client) runBattle(ctx context.Context) {
	ticker := time.NewTicker(c.flushInterval)
	defer ticker.Stop()
	buf := make([]BattleRecord, 0, c.batchSize)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.insertBattle(fctx, buf); err != nil {
			metrics.ClickHouseRowsTotal.WithLabelValues("battle_record", "failed").Add(float64(len(buf)))
			c.logger.Warn("clickhouse insert battle_record failed, dropping batch",
				zap.Int("rows", len(buf)), zap.Error(err))
		} else {
			metrics.ClickHouseRowsTotal.WithLabelValues("battle_record", "written").Add(float64(len(buf)))
		}
		buf = buf[:0]
	}
	for {
		select {
		case <-ctx.Done():
			// 尽量把已入队的数据刷出去，但不能使用已取消的 ctx。
			for {
				select {
				case row := <-c.battleCh:
					buf = append(buf, row)
					if len(buf) >= c.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		case row := <-c.battleCh:
			buf = append(buf, row)
			if len(buf) >= c.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (c *Client) runRisk(ctx context.Context) {
	ticker := time.NewTicker(c.flushInterval)
	defer ticker.Stop()
	buf := make([]RiskEvent, 0, c.batchSize)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.insertRisk(fctx, buf); err != nil {
			metrics.ClickHouseRowsTotal.WithLabelValues("risk_event", "failed").Add(float64(len(buf)))
			c.logger.Warn("clickhouse insert risk_event failed, dropping batch",
				zap.Int("rows", len(buf)), zap.Error(err))
		} else {
			metrics.ClickHouseRowsTotal.WithLabelValues("risk_event", "written").Add(float64(len(buf)))
		}
		buf = buf[:0]
	}
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case row := <-c.riskCh:
					buf = append(buf, row)
					if len(buf) >= c.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		case row := <-c.riskCh:
			buf = append(buf, row)
			if len(buf) >= c.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

const insertBattleSQL = `INSERT INTO battle_record
(id, battle_id, player_id, stage_id, seed, actions_json, result_json, verified, verify_mode, created_at)`

func (c *Client) insertBattle(ctx context.Context, rows []BattleRecord) error {
	batch, err := c.conn.PrepareBatch(ctx, insertBattleSQL)
	if err != nil {
		return err
	}
	for _, r := range rows {
		var verified uint8
		if r.Verified {
			verified = 1
		}
		if err := batch.Append(
			r.ID, r.BattleID, r.PlayerID, r.StageID, r.Seed,
			r.ActionsJSON, r.ResultJSON, verified, r.VerifyMode, r.CreatedAt,
		); err != nil {
			return err
		}
	}
	return batch.Send()
}

const insertRiskSQL = `INSERT INTO risk_event
(id, event_type, player_id, battle_id, severity, detail, created_at)`

func (c *Client) insertRisk(ctx context.Context, rows []RiskEvent) error {
	batch, err := c.conn.PrepareBatch(ctx, insertRiskSQL)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := batch.Append(
			r.ID, r.EventType, r.PlayerID, r.BattleID, r.Severity, r.Detail, r.CreatedAt,
		); err != nil {
			return err
		}
	}
	return batch.Send()
}
