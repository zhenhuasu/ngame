package reward

import (
	"context"
	"fmt"
	"time"

	inventoryv1 "ngame/api/gen/go/inventory/v1"
	playerv1 "ngame/api/gen/go/player/v1"
	walletv1 "ngame/api/gen/go/wallet/v1"
)

// Clients 聚合发奖依赖的下游领域客户端。
//
// 使用各服务生成的 gRPC 客户端接口，单测可直接注入现有 fake；任一字段为 nil 时
// 对应发放步骤按 GrantSpec 的降级/客户端缺失策略处理。
type Clients struct {
	Wallet    walletv1.WalletClient
	Player    playerv1.PlayerClient
	Inventory inventoryv1.InventoryClient
}

// GrantSpec 描述一次奖励发放的幂等键与调用方差异化配置。
//
// rank/arena 赛季结算与 admin 管理端发奖在 wallet biz_id 后缀、player 回退、
// 经验 biz_id 后缀、超时与错误包装上存在历史差异，统一通过 Spec 参数化以避免行为变化。
type GrantSpec struct {
	// BizType 是 wallet 账本业务类型（如 rank_season_reward / arena_season_reward / admin_grant）。
	BizType string
	// BizID 是基础业务幂等键；各渠道按规则追加币种/经验/道具后缀。
	BizID string
	// WalletBizIDWithCurrency 为 true 时 wallet 的 biz_id 追加 ":"+currency（arena 语义）；
	// false 时金币与钻石共用基础 biz_id（rank/admin 语义）。
	WalletBizIDWithCurrency bool
	// AllowPlayerFallback 为 true 且 wallet 客户端缺失时，金币/钻石回退调用 player.AddReward，
	// biz_id 分别追加 :gold/:diamond（rank 历史兜底语义）。
	AllowPlayerFallback bool
	// ExpBizIDSuffix 是经验发放的 biz_id 后缀（rank/arena 为 ":exp"，admin 为空复用基础 biz_id）。
	ExpBizIDSuffix string
	// Timeout 是单步下游调用超时；<=0 表示不额外设置超时，沿用 ctx（admin 现状）。
	Timeout time.Duration
	// WrapError 可选，包装下游调用失败并保留步骤上下文；nil 时使用 fmt.Errorf("%s: %w", step, err)。
	WrapError func(step string, err error) error
	// ClientError 可选，构造下游客户端缺失错误；nil 时返回 fmt.Errorf("%s client unavailable", name)。
	ClientError func(name string) error
}

// Granter 是跨服务共享的奖励发放执行器。
//
// 固定按 gold → diamond → exp → items 顺序调用下游幂等接口：任一步失败直接返回，
// 已成功步骤由下游 biz_id 幂等去重，调用方重试可继续补齐剩余步骤。
type Granter struct {
	clients Clients
}

// NewGranter 构造发奖执行器。
func NewGranter(clients Clients) *Granter {
	return &Granter{clients: clients}
}

// Grant 按统一顺序幂等发放奖励；rw 为空或空奖励时直接返回 nil。
func (g *Granter) Grant(ctx context.Context, playerID int64, rw *Reward, spec GrantSpec) error {
	if rw == nil || rw.IsEmpty() {
		return nil
	}
	wrap := spec.WrapError
	if wrap == nil {
		wrap = func(step string, err error) error { return fmt.Errorf("%s: %w", step, err) }
	}
	clientErr := spec.ClientError
	if clientErr == nil {
		clientErr = func(name string) error { return fmt.Errorf("%s client unavailable", name) }
	}

	if rw.Gold > 0 || rw.Diamond > 0 {
		if g.clients.Wallet != nil {
			for _, cur := range []struct {
				currency string
				amount   int64
			}{{"gold", rw.Gold}, {"diamond", rw.Diamond}} {
				if cur.amount <= 0 {
					continue
				}
				bizID := spec.BizID
				if spec.WalletBizIDWithCurrency {
					bizID = bizID + ":" + cur.currency
				}
				err := withOptionalTimeout(ctx, spec.Timeout, func(callCtx context.Context) error {
					_, err := g.clients.Wallet.Credit(callCtx, &walletv1.CreditRequest{
						PlayerId: playerID,
						Amount:   cur.amount,
						BizType:  spec.BizType,
						BizId:    bizID,
						Currency: cur.currency,
					})
					return err
				})
				if err != nil {
					return wrap("credit "+cur.currency, err)
				}
			}
		} else if spec.AllowPlayerFallback {
			for _, cur := range []struct {
				currency string
				amount   int64
			}{{"gold", rw.Gold}, {"diamond", rw.Diamond}} {
				if cur.amount <= 0 {
					continue
				}
				if g.clients.Player == nil {
					return clientErr("player")
				}
				err := withOptionalTimeout(ctx, spec.Timeout, func(callCtx context.Context) error {
					req := &playerv1.AddRewardRequest{PlayerId: playerID, BizId: spec.BizID + ":" + cur.currency}
					if cur.currency == "gold" {
						req.Gold = cur.amount
					} else {
						req.Diamond = cur.amount
					}
					_, err := g.clients.Player.AddReward(callCtx, req)
					return err
				})
				if err != nil {
					return wrap("grant "+cur.currency, err)
				}
			}
		} else {
			return clientErr("wallet")
		}
	}

	if rw.Exp > 0 {
		if g.clients.Player == nil {
			return clientErr("player")
		}
		err := withOptionalTimeout(ctx, spec.Timeout, func(callCtx context.Context) error {
			_, err := g.clients.Player.AddReward(callCtx, &playerv1.AddRewardRequest{
				PlayerId: playerID,
				Exp:      rw.Exp,
				BizId:    spec.BizID + spec.ExpBizIDSuffix,
			})
			return err
		})
		if err != nil {
			return wrap("grant exp", err)
		}
	}

	for _, it := range rw.Items {
		if g.clients.Inventory == nil {
			return clientErr("inventory")
		}
		itemBizID := fmt.Sprintf("%s:item:%d", spec.BizID, it.ItemID)
		err := withOptionalTimeout(ctx, spec.Timeout, func(callCtx context.Context) error {
			_, err := g.clients.Inventory.AddItem(callCtx, &inventoryv1.AddItemRequest{
				PlayerId: playerID,
				ItemId:   it.ItemID,
				Count:    it.Count,
				BizId:    itemBizID,
			})
			return err
		})
		if err != nil {
			itemID := it.ItemID
			return wrap(fmt.Sprintf("grant item %d", itemID), err)
		}
	}
	return nil
}

// withOptionalTimeout 在 timeout>0 时为单步下游调用设置独立超时，避免慢下游拖垮整批发放。
func withOptionalTimeout(ctx context.Context, timeout time.Duration, fn func(context.Context) error) error {
	if timeout <= 0 {
		return fn(ctx)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return fn(callCtx)
}
