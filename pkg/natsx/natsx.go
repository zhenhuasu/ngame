// Package natsx 封装 NATS JetStream 的连接、发布与订阅。
//
// 使用 JetStream 而非 core NATS，是为了获得消息持久化与至少一次投递，
// 保证战斗结算后即使消费者短暂离线也不会丢奖励。
// 消息头里透传 W3C traceparent，使异步消费链路也能归属到同一 trace。
package natsx

import (
	"context"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"ngame/pkg/metrics"
)

// headerCarrier 用 nats.Header 实现 OpenTelemetry 的 TextMapCarrier。
type headerCarrier nats.Header

func (c headerCarrier) Get(key string) string { return nats.Header(c).Get(key) }
func (c headerCarrier) Set(key, value string) { nats.Header(c).Set(key, value) }
func (c headerCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// Client 持有 NATS 连接与 JetStream 上下文。
type Client struct {
	NC     *nats.Conn
	JS     jetstream.JetStream
	Stream jetstream.Stream

	// consumes 保存消费者句柄：丢弃 Consume 返回值会让 JetStream 消费者被回收/停止。
	consumes []jetstream.ConsumeContext
}

// Connect 建立连接并确保事件流存在。
func Connect(ctx context.Context, url, streamName string) (*Client, error) {
	nc, err := nats.Connect(url)
	if err != nil {
		return nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	stream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: streamName,
		Subjects: []string{
			"battle.>", "player.>", "payment.>", "mail.>", "inventory.>", "risk.>", "shop.>", "arena.>",
		},
	})
	if err != nil {
		nc.Close()
		return nil, err
	}
	return &Client{NC: nc, JS: js, Stream: stream}, nil
}

// Publish 发布一条事件，并把当前上下文中的 traceparent 写入消息头。
// key 用于与 Kafka 驱动保持统一签名；NATS subject 本身无需分区 key，这里写入消息头备查。
func (c *Client) Publish(ctx context.Context, subject, key string, data []byte) error {
	msg := &nats.Msg{Subject: subject, Data: data, Header: nats.Header{}}
	otel.GetTextMapPropagator().Inject(ctx, headerCarrier(msg.Header))
	if key != "" {
		msg.Header.Set("Ngame-Partition-Key", key)
	}
	start := time.Now()
	_, err := c.JS.PublishMsg(ctx, msg)
	metrics.MQPublishDuration.WithLabelValues("nats", subject).Observe(time.Since(start).Seconds())
	result := "ok"
	if err != nil {
		result = "error"
	}
	metrics.MQPublishedTotal.WithLabelValues("nats", subject, result).Inc()
	return err
}

// Subscribe 创建持久化消费者并处理消息。handler 返回错误时消息会被 Nak 重投。
//
// 消费时会从消息头提取 traceparent 并以该上下文调用 handler，
// 同时为每条消息创建消费 span 并记录消费结果指标。
func (c *Client) Subscribe(ctx context.Context, subject, durable string, handler func(context.Context, []byte) error) error {
	cons, err := c.Stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       durable,
		FilterSubject: subject,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return err
	}
	cc, err := cons.Consume(func(msg jetstream.Msg) {
		// 从消息头恢复生产方上下文，消费 span 会挂到同一 trace 下
		mctx := otel.GetTextMapPropagator().Extract(context.Background(), headerCarrier(msg.Headers()))
		mctx, span := otel.Tracer("ngame/natsx").Start(mctx, "consume "+subject,
			trace.WithSpanKind(trace.SpanKindConsumer),
			trace.WithAttributes(attribute.String("messaging.subject", subject)),
		)
		defer span.End()

		start := time.Now()
		if err := handler(mctx, msg.Data()); err != nil {
			span.RecordError(err)
			metrics.NATSConsumedTotal.WithLabelValues(subject, "error").Inc()
			metrics.MQConsumedTotal.WithLabelValues("nats", subject, "error").Inc()
			metrics.MQConsumeDuration.WithLabelValues("nats", subject, "error").Observe(time.Since(start).Seconds())
			_ = msg.Nak()
			return
		}
		metrics.NATSConsumedTotal.WithLabelValues(subject, "ok").Inc()
		metrics.MQConsumedTotal.WithLabelValues("nats", subject, "ok").Inc()
		metrics.MQConsumeDuration.WithLabelValues("nats", subject, "ok").Observe(time.Since(start).Seconds())
		_ = msg.Ack()
	})
	if err != nil {
		return err
	}
	c.consumes = append(c.consumes, cc)
	return nil
}

// Close 停止消费者并关闭连接。
func (c *Client) Close() {
	for _, cc := range c.consumes {
		cc.Stop()
	}
	if c.NC != nil {
		c.NC.Close()
	}
}
