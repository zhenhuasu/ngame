// gateway 服务入口：对外提供 HTTP 短链接接口，内部转 gRPC。
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.uber.org/zap"

	"ngame/internal/gateway/client"
	"ngame/internal/gateway/handler"
	"ngame/internal/gateway/router"
	"ngame/internal/gateway/session"
	"ngame/pkg/app"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	zlog "ngame/pkg/log"
	"ngame/pkg/ratelimit"
	"ngame/pkg/redis"
	"ngame/pkg/registry"
)

func main() {
	cfgPath := flag.String("config", "configs/local/gateway.yaml", "config file path")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	logger, err := zlog.New(cfg.Log)
	if err != nil {
		log.Fatalf("init log: %v", err)
	}
	defer logger.Sync()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shutdownTracing, err := app.InitObservability(ctx, cfg, logger)
	if err != nil {
		logger.Fatal("init observability", zap.Error(err))
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		logger.Fatal("connect etcd", zap.Error(err))
	}
	defer etcdCli.Close()
	// 注册 etcd resolver，网关即可用服务名发现所有下游
	registry.InitResolver(etcdCli)

	breaker := circuitbreaker.New(cfg.CircuitBreaker)
	clients, err := client.Dial(cfg.Env, logger, breaker)
	if err != nil {
		logger.Fatal("dial downstreams", zap.Error(err))
	}
	defer clients.Close()

	// Redis 用于分布式限流与会话版本共享缓存；未配置地址时降级为仅本地令牌桶/本地缓存。
	var limiter *ratelimit.Limiter
	var sessionValidator *session.Validator
	if cfg.Redis.Addr != "" || len(cfg.Redis.Addrs) > 0 {
		rdb, err := redis.Open(cfg.Redis)
		if err != nil {
			if !cfg.RateLimit.FailOpen {
				logger.Fatal("open redis", zap.Error(err))
			}
			logger.Warn("redis unavailable, distributed rate limit disabled", zap.Error(err))
			// Redis 不可用时仍构造校验器（无共享缓存），未命中回源 account；account 不可用才 fail-open。
			if cfg.JWT.EnforceSessionVersion {
				sessionValidator = session.NewValidator(clients.Account, nil, cfg.JWT, logger)
			}
		} else {
			defer rdb.Close()
			limiter = ratelimit.New(rdb, "ratelimit:", cfg.RateLimit.FailOpen)
			if cfg.JWT.EnforceSessionVersion {
				sessionValidator = session.NewValidator(clients.Account, rdb, cfg.JWT, logger)
			}
		}
	} else if cfg.JWT.EnforceSessionVersion {
		sessionValidator = session.NewValidator(clients.Account, nil, cfg.JWT, logger)
	}

	h := handler.New(clients, cfg.Risk, sessionValidator, logger)
	engine := router.New(h, cfg, logger, limiter, sessionValidator)

	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		// 最外层使用 otelhttp 为每个请求创建服务端 span，下游 gRPC 复用同一 context 实现链路透传
		Handler: otelhttp.NewHandler(engine, "gateway"),
		// 显式设置超时与头部上限，防止慢连接/超大请求头在高并发下耗尽连接与内存资源；
		// 网关下游 gRPC 默认 5s 超时，因此读写超时留出足够余量。
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	go func() {
		logger.Info("gateway started", zap.String("addr", cfg.HTTPAddr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatal("http serve", zap.Error(err))
		}
	}()

	app.WaitForSignal()
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	logger.Info("gateway stopped")
}
