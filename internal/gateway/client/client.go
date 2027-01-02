// Package client 封装网关到各下游服务的 gRPC 客户端。
package client

import (
	"go.uber.org/zap"
	"google.golang.org/grpc"

	accountv1 "ngame/api/gen/go/account/v1"
	adminv1 "ngame/api/gen/go/admin/v1"
	arenav1 "ngame/api/gen/go/arena/v1"
	battlev1 "ngame/api/gen/go/battle/v1"
	configv1 "ngame/api/gen/go/config/v1"
	inventoryv1 "ngame/api/gen/go/inventory/v1"
	mailv1 "ngame/api/gen/go/mail/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	presencev1 "ngame/api/gen/go/presence/v1"
	rankv1 "ngame/api/gen/go/rank/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	socialv1 "ngame/api/gen/go/social/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/pkg/circuitbreaker"
	"ngame/pkg/grpcx"
	"ngame/pkg/registry"
)

// Clients 聚合所有下游 gRPC 客户端。
type Clients struct {
	Account   accountv1.AccountClient
	Admin     adminv1.AdminClient
	Player    playerv1.PlayerClient
	Config    configv1.ConfigClient
	Battle    battlev1.BattleClient
	Rank      rankv1.RankClient
	Presence  presencev1.PresenceClient
	Inventory inventoryv1.InventoryClient
	Mail      mailv1.MailClient
	Payment   paymentv1.PaymentClient
	Wallet    walletv1.WalletClient
	Shop      shopv1.ShopClient
	Social    socialv1.SocialClient
	Arena     arenav1.ArenaClient

	conns []*grpc.ClientConn
}

// Dial 通过 etcd 服务名建立所有下游连接。
// gRPC 是懒连接，Dial 本身不会阻塞等待服务可用。
// breaker 用于按方法熔断，nil 表示不熔断。
func Dial(env string, logger *zap.Logger, breaker *circuitbreaker.Manager) (*Clients, error) {
	return DialWithPolicy(env, logger, breaker, grpcx.DefaultTimeoutPolicy())
}

// DialWithPolicy 使用指定超时策略建立全部下游连接，网关启动时注入配置生成的策略。
func DialWithPolicy(env string, logger *zap.Logger, breaker *circuitbreaker.Manager, policy grpcx.TimeoutPolicy) (*Clients, error) {
	var conns []*grpc.ClientConn
	cleanup := func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}
	dial := func(service string) (*grpc.ClientConn, error) {
		return grpcx.DialWithPolicy(registry.Target(env, service), logger, breaker, policy)
	}
	mustDial := func(service string) (*grpc.ClientConn, error) {
		conn, err := dial(service)
		if err != nil {
			cleanup()
			return nil, err
		}
		conns = append(conns, conn)
		return conn, nil
	}

	accConn, err := mustDial("account")
	if err != nil {
		return nil, err
	}
	adminConn, err := mustDial("admin")
	if err != nil {
		return nil, err
	}
	playerConn, err := mustDial("player")
	if err != nil {
		return nil, err
	}
	configConn, err := mustDial("config")
	if err != nil {
		return nil, err
	}
	battleConn, err := mustDial("battle")
	if err != nil {
		return nil, err
	}
	rankConn, err := mustDial("rank")
	if err != nil {
		return nil, err
	}
	presenceConn, err := mustDial("presence")
	if err != nil {
		return nil, err
	}
	invConn, err := mustDial("inventory")
	if err != nil {
		return nil, err
	}
	mailConn, err := mustDial("mail")
	if err != nil {
		return nil, err
	}
	payConn, err := mustDial("payment")
	if err != nil {
		return nil, err
	}
	walletConn, err := mustDial("wallet")
	if err != nil {
		return nil, err
	}
	shopConn, err := mustDial("shop")
	if err != nil {
		return nil, err
	}
	socialConn, err := mustDial("social")
	if err != nil {
		return nil, err
	}
	arenaConn, err := mustDial("arena")
	if err != nil {
		return nil, err
	}

	return &Clients{
		Account:   accountv1.NewAccountClient(accConn),
		Admin:     adminv1.NewAdminClient(adminConn),
		Player:    playerv1.NewPlayerClient(playerConn),
		Config:    configv1.NewConfigClient(configConn),
		Battle:    battlev1.NewBattleClient(battleConn),
		Rank:      rankv1.NewRankClient(rankConn),
		Presence:  presencev1.NewPresenceClient(presenceConn),
		Inventory: inventoryv1.NewInventoryClient(invConn),
		Mail:      mailv1.NewMailClient(mailConn),
		Payment:   paymentv1.NewPaymentClient(payConn),
		Wallet:    walletv1.NewWalletClient(walletConn),
		Shop:      shopv1.NewShopClient(shopConn),
		Social:    socialv1.NewSocialClient(socialConn),
		Arena:     arenav1.NewArenaClient(arenaConn),
		conns:     conns,
	}, nil
}

// Close 关闭所有下游连接。
func (c *Clients) Close() {
	for _, conn := range c.conns {
		_ = conn.Close()
	}
}
