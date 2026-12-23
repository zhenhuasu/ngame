package broker

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"ngame/pkg/config"
	"ngame/pkg/kafka"
	"ngame/pkg/natsx"
)

// Open 根据配置创建对应驱动的 Broker。
//
// mq.driver 为空时默认 nats，保持本地开发与既有部署兼容；
// driver=kafka 时使用 mq.brokers 与 kafka.* 连接参数。
func Open(ctx context.Context, cfg *config.Config, logger *zap.Logger) (Broker, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.MQ.Driver))
	if driver == "" {
		driver = "nats"
	}
	switch driver {
	case "nats":
		return natsx.Connect(ctx, cfg.NATS.URL, cfg.NATS.Stream)
	case "kafka":
		if len(cfg.MQ.Brokers) == 0 {
			return nil, fmt.Errorf("mq.brokers required when mq.driver=kafka")
		}
		return kafka.New(cfg.MQ, cfg.Kafka, logger)
	default:
		return nil, fmt.Errorf("unsupported mq driver %q", driver)
	}
}
