// Package kafka 实现基于 segmentio/kafka-go 的消息发布与消费。
//
// 生产端使用同步写入（默认 acks=all），保证 outbox relay 只在 Broker 确认后
// 才把事件标记为 published；消费端手动提交位点，处理失败时不提交并原地重试，
// 保证至少一次投递，具体业务幂等由消费方按 biz_id/battle_id 去重。
package kafka

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl"
	"github.com/segmentio/kafka-go/sasl/plain"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"ngame/pkg/config"
	"ngame/pkg/metrics"
)

// headerCarrier 用 kafka.Header 切片适配 OpenTelemetry 的 TextMapCarrier。
type headerCarrier []kafkago.Header

func (c headerCarrier) Get(key string) string {
	for _, h := range c {
		if strings.EqualFold(h.Key, key) {
			return string(h.Value)
		}
	}
	return ""
}

func (c *headerCarrier) Set(key, value string) {
	for i := range *c {
		if strings.EqualFold((*c)[i].Key, key) {
			(*c)[i].Value = []byte(value)
			return
		}
	}
	*c = append(*c, kafkago.Header{Key: key, Value: []byte(value)})
}

func (c headerCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for _, h := range c {
		keys = append(keys, h.Key)
	}
	return keys
}

// Client 持有 Kafka Writer、消费 Reader 与连接参数。
type Client struct {
	brokers     []string
	topicPrefix string
	groupPrefix string
	writer      *kafkago.Writer
	logger      *zap.Logger
	tlsCfg      *tls.Config
	sasl        sasl.Mechanism

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	readers []*kafkago.Reader
	closed  bool
}

// New 构造 Kafka 客户端。
//
// 生产/消费均使用必需的 SASL/TLS 参数（可选）；Writer 使用同步写入以便上层
// outbox 能感知发布失败并重试，RequiredAcks 默认 all。
func New(mq config.MQConfig, cfg config.KafkaConfig, logger *zap.Logger) (*Client, error) {
	if len(mq.Brokers) == 0 {
		return nil, fmt.Errorf("kafka brokers required")
	}
	topicPrefix := mq.TopicPrefix
	if topicPrefix == "" {
		topicPrefix = "ngame."
	}
	groupPrefix := mq.GroupPrefix
	if groupPrefix == "" {
		groupPrefix = "ngame-"
	}
	compression, err := parseCompression(cfg.Compression)
	if err != nil {
		return nil, err
	}
	acks, err := parseRequiredAcks(cfg.RequiredAcks)
	if err != nil {
		return nil, err
	}
	tlsCfg := tlsConfig(cfg)
	sasl := saslMechanism(cfg)
	transport := &kafkago.Transport{
		TLS:  tlsCfg,
		SASL: sasl,
	}
	writer := &kafkago.Writer{
		Addr:                   kafkago.TCP(mq.Brokers...),
		Balancer:               &kafkago.Hash{},
		RequiredAcks:           acks,
		Compression:            compression,
		Async:                  false,
		BatchSize:              100,
		BatchTimeout:           10 * time.Millisecond,
		WriteTimeout:           10 * time.Second,
		ReadTimeout:            10 * time.Second,
		Transport:              transport,
		AllowAutoTopicCreation: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Client{
		brokers:     mq.Brokers,
		topicPrefix: topicPrefix,
		groupPrefix: groupPrefix,
		writer:      writer,
		logger:      logger,
		tlsCfg:      tlsCfg,
		sasl:        sasl,
		ctx:         ctx,
		cancel:      cancel,
	}, nil
}

// Publish 同步发布一条消息到 ngame.<subject> topic，并把 key 哈希到固定分区保序。
func (c *Client) Publish(ctx context.Context, subject, key string, data []byte) error {
	headers := make(headerCarrier, 0, 4)
	otel.GetTextMapPropagator().Inject(ctx, &headers)
	msg := kafkago.Message{
		Topic:   c.topicPrefix + subject,
		Value:   data,
		Headers: []kafkago.Header(headers),
	}
	if key != "" {
		msg.Key = []byte(key)
	}
	start := time.Now()
	err := c.writer.WriteMessages(ctx, msg)
	metrics.MQPublishDuration.WithLabelValues("kafka", subject).Observe(time.Since(start).Seconds())
	result := "ok"
	if err != nil {
		result = "error"
	}
	metrics.MQPublishedTotal.WithLabelValues("kafka", subject, result).Inc()
	return err
}

// Subscribe 启动一个消费组 Reader，持续拉取并处理消息。
//
// 为保持同分区顺序与至少一次语义：handler 失败时原地指数退避重试，直到成功或
// 进程退出；成功后才提交位点。这个模型适合玩家事件这类按 player_id 分区的小流量主题，
// 单个毒消息不会导致位点丢失，但会阻塞该分区，因此 handler 必须对非法数据快速返回 nil。
func (c *Client) Subscribe(ctx context.Context, subject, group string, handler func(context.Context, []byte) error) error {
	topic := c.topicPrefix + subject
	groupID := c.groupPrefix + group
	// Reader 复用与 Writer 相同的 SASL/TLS 参数；zap 日志器不参与连接。
	dialer := &kafkago.Dialer{
		Timeout:       10 * time.Second,
		DualStack:     true,
		TLS:           c.tlsCfg,
		SASLMechanism: c.sasl,
	}
	reader := kafkago.NewReader(kafkago.ReaderConfig{
		Brokers:  c.brokers,
		GroupID:  groupID,
		Topic:    topic,
		MinBytes: 1,
		MaxBytes: 10 << 20,
		MaxWait:  500 * time.Millisecond,
		// 新消费组无已提交位点时从头消费：宁可重放历史（依赖消费方幂等去重），
		// 也不因服务刚启动尚未完成 rebalance 而跳过已写入的事件导致漏发奖励。
		StartOffset: kafkago.FirstOffset,
		// 服务先于 topic 创建/分区扩容启动时，首次 join 可能只分到 0 个分区且不会再触发
		// rebalance；开启分区监听后 Reader 会周期性刷新并重新加入消费组。
		WatchPartitionChanges: true,
		Dialer:                dialer,
		ErrorLogger: kafkago.LoggerFunc(func(msg string, args ...any) {
			c.logger.Warn("kafka reader", zap.String("message", fmt.Sprintf(msg, args...)))
		}),
	})
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = reader.Close()
		return errors.New("kafka client closed")
	}
	c.readers = append(c.readers, reader)
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer reader.Close()
		subCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(c.ctx, cancel)
		defer stop()

		for {
			msg, err := reader.FetchMessage(subCtx)
			if err != nil {
				if subCtx.Err() != nil || errors.Is(err, context.Canceled) {
					return
				}
				metrics.MQConsumedTotal.WithLabelValues("kafka", subject, "fetch_error").Inc()
				c.logger.Warn("kafka fetch failed", zap.String("topic", topic), zap.Error(err))
				if !sleepCtx(subCtx, 500*time.Millisecond) {
					return
				}
				continue
			}

			// 处理失败不提交位点并退避重试；仅当进程退出才放弃当前消息。
			backoff := 200 * time.Millisecond
			for {
				hc := headerCarrier(msg.Headers)
				// 以 subCtx 作为父上下文，进程退出时正在执行的 handler 也能被取消，
				// 避免 Close 一直等待阻塞的下游调用。
				mctx := otel.GetTextMapPropagator().Extract(subCtx, &hc)
				mctx, span := otel.Tracer("ngame/kafka").Start(mctx, "consume "+subject,
					trace.WithSpanKind(trace.SpanKindConsumer),
					trace.WithAttributes(
						attribute.String("messaging.system", "kafka"),
						attribute.String("messaging.destination.name", topic),
					))
				start := time.Now()
				err := handler(mctx, msg.Value)
				span.End()
				if err == nil {
					metrics.MQConsumeDuration.WithLabelValues("kafka", subject, "ok").Observe(time.Since(start).Seconds())
					break
				}
				metrics.MQConsumeDuration.WithLabelValues("kafka", subject, "error").Observe(time.Since(start).Seconds())
				metrics.MQConsumedTotal.WithLabelValues("kafka", subject, "error").Inc()
				c.logger.Warn("kafka handler failed, retrying",
					zap.String("topic", topic), zap.Error(err))
				if !sleepCtx(subCtx, backoff) {
					return
				}
				if backoff < 30*time.Second {
					backoff *= 2
				}
			}
			for {
				if err := reader.CommitMessages(subCtx, msg); err != nil {
					if subCtx.Err() != nil {
						return
					}
					c.logger.Warn("kafka commit failed", zap.String("topic", topic), zap.Error(err))
					if !sleepCtx(subCtx, time.Second) {
						return
					}
					continue
				}
				break
			}
			metrics.MQConsumedTotal.WithLabelValues("kafka", subject, "ok").Inc()
		}
	}()
	return nil
}

// Close 取消所有消费协程、关闭 Reader 与 Writer。
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	readers := append([]*kafkago.Reader(nil), c.readers...)
	c.mu.Unlock()

	c.cancel()
	for _, r := range readers {
		_ = r.Close()
	}
	c.wg.Wait()
	if err := c.writer.Close(); err != nil {
		c.logger.Warn("close kafka writer", zap.Error(err))
	}
}

func parseCompression(s string) (kafkago.Compression, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "snappy":
		return kafkago.Snappy, nil
	case "gzip":
		return kafkago.Gzip, nil
	case "lz4":
		return kafkago.Lz4, nil
	case "zstd":
		return kafkago.Zstd, nil
	case "none":
		return 0, nil
	default:
		return 0, fmt.Errorf("unsupported kafka compression %q", s)
	}
}

func parseRequiredAcks(s string) (kafkago.RequiredAcks, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return kafkago.RequireAll, nil
	case "leader", "local":
		return kafkago.RequireOne, nil
	case "none":
		return kafkago.RequireNone, nil
	default:
		return 0, fmt.Errorf("unsupported kafka required_acks %q", s)
	}
}

func tlsConfig(cfg config.KafkaConfig) *tls.Config {
	if !cfg.TLSEnabled {
		return nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS12}
}

func saslMechanism(cfg config.KafkaConfig) sasl.Mechanism {
	if cfg.SASLUsername == "" && cfg.SASLPassword == "" {
		return nil
	}
	return plain.Mechanism{Username: cfg.SASLUsername, Password: cfg.SASLPassword}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
