// Package log 封装 zap，提供统一的结构化日志入口。
package log

import (
	"go.uber.org/zap"

	"ngame/pkg/config"
)

// New 根据配置构造 zap Logger。开发模式输出彩色可读日志，生产模式输出 JSON。
func New(cfg config.LogConfig) (*zap.Logger, error) {
	var zc zap.Config
	if cfg.Development {
		zc = zap.NewDevelopmentConfig()
	} else {
		zc = zap.NewProductionConfig()
	}
	if cfg.Level != "" {
		lvl, err := zap.ParseAtomicLevel(cfg.Level)
		if err != nil {
			return nil, err
		}
		zc.Level = lvl
	}
	return zc.Build()
}
