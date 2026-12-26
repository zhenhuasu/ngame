package broker

import (
	"context"
	"encoding/json"

	"go.uber.org/zap"
)

// SubscribeJSON 订阅 JSON 消息并在解码失败时记录日志后确认消息。
//
// 非法消息重投也无法处理，返回 nil 可避免 Kafka 分区/消费组无限阻塞；
// handler 返回错误仍会触发驱动重试，保持业务幂等语义。
func SubscribeJSON[T any](ctx context.Context, b Broker, subject, group string, logger *zap.Logger, handler func(context.Context, T) error) error {
	return b.Subscribe(ctx, subject, group, func(c context.Context, data []byte) error {
		var evt T
		if err := json.Unmarshal(data, &evt); err != nil {
			if logger != nil {
				logger.Error("decode "+subject, zap.Error(err))
			}
			return nil
		}
		return handler(c, evt)
	})
}
