// Package broker 定义异步消息中间件的统一抽象。
//
// 业务服务只依赖 Broker 接口发布/订阅事件，具体驱动（NATS JetStream 或 Kafka）
// 由配置选择；这样本地可以使用轻量 NATS，生产切换到 Kafka 时无需改动业务代码。
//
// 投递语义为至少一次：发布方可能重发，消费方必须用业务幂等键去重。
package broker

import "context"

// Broker 是消息发布与订阅的统一接口。
type Broker interface {
	// Publish 发布一条消息。key 用于分区保序（Kafka 使用 player_id 等实体 ID），
	// NATS 驱动会忽略该字段。
	Publish(ctx context.Context, subject, key string, data []byte) error
	// Subscribe 以消费组/持久化消费者订阅 subject。
	// handler 返回错误时消息不会被确认，驱动会重试（Kafka 阻塞该分区直到成功或 ctx 结束）。
	Subscribe(ctx context.Context, subject, group string, handler func(context.Context, []byte) error) error
	// Close 释放连接与后台消费协程。
	Close()
}
