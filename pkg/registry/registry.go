// Package registry 实现基于 etcd 的服务注册与 gRPC 服务发现。
//
// 服务启动时把自身地址写入 /<env>/<service>/<addr> 并保持租约；
// gRPC 客户端使用 etcd:///<env>/<service> 作为 target，由本包注册的
// resolver 监听前缀变化并实时更新地址列表。
package registry

import (
	"context"
	"fmt"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/resolver"
)

// Scheme 是 gRPC 目标地址使用的协议前缀。
const Scheme = "etcd"

// Client 创建 etcd 客户端。
func Client(endpoints []string) (*clientv3.Client, error) {
	return clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
}

// Registrar 表示一个已注册的服务实例。
type Registrar struct {
	cli    *clientv3.Client
	key    string
	lease  clientv3.LeaseID
	ctx    context.Context
	cancel context.CancelFunc
}

// Register 注册服务实例并保持租约。调用方需在退出时调用 Close。
func Register(cli *clientv3.Client, env, service, addr string, ttl int) (*Registrar, error) {
	ctx, cancel := context.WithCancel(context.Background())
	lease, err := cli.Grant(ctx, int64(ttl))
	if err != nil {
		cancel()
		return nil, err
	}
	key := fmt.Sprintf("/%s/%s/%s", env, service, addr)
	if _, err := cli.Put(ctx, key, addr, clientv3.WithLease(lease.ID)); err != nil {
		cancel()
		return nil, err
	}
	ch, err := cli.KeepAlive(ctx, lease.ID)
	if err != nil {
		cancel()
		return nil, err
	}
	// 持续消费 keepalive 通道，租约异常时由 etcd 自动过期该 key
	go func() {
		for range ch {
		}
	}()
	return &Registrar{cli: cli, key: key, lease: lease.ID, ctx: ctx, cancel: cancel}, nil
}

// Close 撤销租约并删除注册信息。
func (r *Registrar) Close() {
	r.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = r.cli.Revoke(ctx, r.lease)
}

// InitResolver 向 gRPC 注册 etcd resolver。每个进程只需调用一次。
func InitResolver(cli *clientv3.Client) {
	resolver.Register(&builder{cli: cli})
}

// Target 拼接 gRPC 目标地址。
func Target(env, service string) string {
	return fmt.Sprintf("%s:///%s/%s", Scheme, env, service)
}

type builder struct {
	cli *clientv3.Client
}

func (b *builder) Scheme() string { return Scheme }

func (b *builder) Build(target resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	path := target.URL.Path
	if path == "" {
		path = target.URL.Opaque
	}
	path = strings.Trim(path, "/")
	if path == "" {
		return nil, fmt.Errorf("registry: empty etcd target")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &etcdResolver{
		ctx:    ctx,
		cancel: cancel,
		cc:     cc,
		cli:    b.cli,
		prefix: "/" + path + "/",
	}
	go r.watch()
	return r, nil
}

type etcdResolver struct {
	ctx    context.Context
	cancel context.CancelFunc
	cc     resolver.ClientConn
	cli    *clientv3.Client
	prefix string
}

func (r *etcdResolver) watch() {
	r.update()
	wch := r.cli.Watch(r.ctx, r.prefix, clientv3.WithPrefix())
	for {
		select {
		case <-r.ctx.Done():
			return
		case _, ok := <-wch:
			if !ok {
				return
			}
			r.update()
		}
	}
}

func (r *etcdResolver) update() {
	resp, err := r.cli.Get(r.ctx, r.prefix, clientv3.WithPrefix())
	if err != nil {
		return
	}
	addrs := make([]resolver.Address, 0, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		addr := strings.TrimPrefix(string(kv.Key), r.prefix)
		if addr != "" {
			addrs = append(addrs, resolver.Address{Addr: addr})
		}
	}
	_ = r.cc.UpdateState(resolver.State{Addresses: addrs})
}

func (r *etcdResolver) ResolveNow(resolver.ResolveNowOptions) {}

func (r *etcdResolver) Close() {
	r.cancel()
}
