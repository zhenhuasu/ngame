package app

import (
	"context"
	"fmt"
	"net"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"ngame/pkg/circuitbreaker"
	"ngame/pkg/config"
	"ngame/pkg/grpcx"
	"ngame/pkg/registry"
)

// grpcGracefulStopTimeout 是等待在途 RPC 完成的最长时间；
// 超时后强制 Stop，避免长连接/卡死请求阻塞滚动发布。
const grpcGracefulStopTimeout = 10 * time.Second

// Node 封装一个 gRPC 服务节点的服务发现、下游连接与网络服务生命周期。
//
// etcd 客户端、resolver、熔断器、下游连接与 gRPC Server 的生命周期高度一致，
// 集中管理可保证所有服务使用相同的注册/监听/优雅退出顺序；业务依赖仍由 main 显式拨号装配。
type Node struct {
	cfg     *config.Config
	logger  *zap.Logger
	etcd    *clientv3.Client
	breaker *circuitbreaker.Manager
	// timeoutPolicy 为所有下游 gRPC 连接提供分级超时预算，来源配置 cfg.RPC。
	timeoutPolicy grpcx.TimeoutPolicy
	conns         []*grpc.ClientConn
}

// OpenNode 连接 etcd 并注册 gRPC resolver。
//
// resolver 每个进程只需初始化一次；失败时直接返回错误由入口决定退出。
func OpenNode(cfg *config.Config, logger *zap.Logger) (*Node, error) {
	etcdCli, err := registry.Client(cfg.Etcd.Endpoints)
	if err != nil {
		return nil, err
	}
	registry.InitResolver(etcdCli)
	return &Node{
		cfg:           cfg,
		logger:        logger,
		etcd:          etcdCli,
		breaker:       circuitbreaker.New(cfg.CircuitBreaker),
		timeoutPolicy: grpcx.NewTimeoutPolicy(cfg.RPC),
	}, nil
}

// Dial 按服务名建立 etcd 目标的下游 gRPC 连接。
//
// grpc.NewClient 是懒连接，下游暂时不可用不会阻塞启动；连接收集到 Node 统一关闭。
func (n *Node) Dial(service string) (*grpc.ClientConn, error) {
	conn, err := grpcx.DialWithPolicy(registry.Target(n.cfg.Env, service), n.logger, n.breaker, n.timeoutPolicy)
	if err != nil {
		return nil, err
	}
	n.conns = append(n.conns, conn)
	return conn, nil
}

// Close 关闭全部下游连接与 etcd 客户端。
//
// 下游连接后进先出关闭，避免关闭 etcd 后仍有 resolver 访问；关闭错误忽略，与进程退出语义一致。
func (n *Node) Close() {
	if n == nil {
		return
	}
	for i := len(n.conns) - 1; i >= 0; i-- {
		_ = n.conns[i].Close()
	}
	n.conns = nil
	if n.etcd != nil {
		_ = n.etcd.Close()
	}
}

// ServeGRPC 注册当前服务到 etcd，启动 gRPC Server 并阻塞直到收到退出信号。
//
// shutdown 在 GracefulStop 前调用，用于取消并等待后台任务（结算/清理/补偿等）；
// 传入 rt.ShutdownWorkers 即可，避免后台循环与在途 RPC 同时退出时产生竞态。
// GracefulStop 超过 grpcGracefulStopTimeout 会降级为强制 Stop，保证进程有界退出。
func (n *Node) ServeGRPC(name string, register func(*grpc.Server), shutdown func(context.Context) error) error {
	reg, err := registry.Register(n.etcd, n.cfg.Env, name, n.cfg.GRPCAddr, n.cfg.Etcd.TTL)
	if err != nil {
		return fmt.Errorf("register service: %w", err)
	}
	defer reg.Close()

	lis, err := net.Listen("tcp", n.cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := grpcx.NewServer(n.logger)
	register(srv)
	go func() {
		if err := srv.Serve(lis); err != nil {
			n.logger.Error("grpc serve", zap.Error(err))
		}
	}()
	n.logger.Info(name+" started", zap.String("addr", n.cfg.GRPCAddr))

	WaitForSignal()
	if shutdown != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultWorkerWaitTimeout)
		if err := shutdown(shutdownCtx); err != nil {
			n.logger.Warn("background workers did not stop in time",
				zap.String("service", name), zap.Error(err))
		}
		cancel()
	}

	stopped := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(grpcGracefulStopTimeout):
		n.logger.Warn("grpc graceful stop timed out, forcing stop", zap.String("service", name))
		srv.Stop()
		<-stopped
	}
	n.logger.Info(name + " stopped")
	return nil
}
