package service

import (
	"strings"
	"time"

	adminv1 "ngame/api/gen/go/admin/v1"
	configv1 "ngame/api/gen/go/config/v1"
	paymentv1 "ngame/api/gen/go/payment/v1"
	shopv1 "ngame/api/gen/go/shop/v1"
	"ngame/pkg/config"
)

const (
	// 默认审批阈值：仅当请求值严格大于阈值时才需要双人审批。
	defaultGrantGoldThreshold    int64 = 1_000_000
	defaultGrantDiamondThreshold int64 = 100_000
	defaultGrantExpThreshold     int64 = 5_000_000
	defaultGrantItemThreshold    int64 = 1_000
	// defaultSessionTTL 是管理员会话默认有效期。
	defaultSessionTTL = 8 * time.Hour
)

// Options 是 admin 服务的可选下游依赖与策略配置。
//
// 使用可选函数而非一次性构造函数参数，保持阶段三批次 A 的 New 调用兼容，
// 仅在 cmd/admin 装配新能力时注入 shop/payment/config 客户端与审批策略。
type Options struct {
	Shop    shopv1.ShopClient
	Payment paymentv1.PaymentClient
	Config  configv1.ConfigAdminClient
	Policy  adminPolicy
}

type adminPolicy struct {
	sessionTTL            time.Duration
	grantGoldThreshold    int64
	grantDiamondThreshold int64
	grantExpThreshold     int64
	grantItemThreshold    int64
	refundAlways          bool
	configChangeAlways    bool
}

// Option 修改 admin 服务可选依赖。
type Option func(*Options)

// WithShopClient 注入商店服务客户端，用于订单查询/关单/退款编排。
func WithShopClient(c shopv1.ShopClient) Option {
	return func(o *Options) { o.Shop = c }
}

// WithPaymentClient 注入支付服务客户端，用于充值订单查询/关单/退款编排。
func WithPaymentClient(c paymentv1.PaymentClient) Option {
	return func(o *Options) { o.Payment = c }
}

// WithConfigAdminClient 注入配置管理客户端，用于配置发布与回滚编排。
func WithConfigAdminClient(c configv1.ConfigAdminClient) Option {
	return func(o *Options) { o.Config = c }
}

// WithAdminConfig 注入会话与审批策略；未配置字段回退安全默认值。
func WithAdminConfig(cfg config.AdminConfig) Option {
	return func(o *Options) { o.Policy = buildAdminPolicy(cfg) }
}

// buildAdminPolicy 将 YAML 配置归一化为运行时策略。
//
// 审批阈值 <=0 视为未配置并回退默认值，避免误配 0 导致所有操作都要审批；
// refund_always/config_change_always 未配置时默认开启，显式 false 才关闭双人审批。
func buildAdminPolicy(cfg config.AdminConfig) adminPolicy {
	p := adminPolicy{
		sessionTTL:            defaultSessionTTL,
		grantGoldThreshold:    defaultGrantGoldThreshold,
		grantDiamondThreshold: defaultGrantDiamondThreshold,
		grantExpThreshold:     defaultGrantExpThreshold,
		grantItemThreshold:    defaultGrantItemThreshold,
		refundAlways:          true,
		configChangeAlways:    true,
	}
	if cfg.SessionTTLHours > 0 {
		p.sessionTTL = time.Duration(cfg.SessionTTLHours) * time.Hour
	}
	if cfg.Approval.GrantGoldThreshold > 0 {
		p.grantGoldThreshold = cfg.Approval.GrantGoldThreshold
	}
	if cfg.Approval.GrantDiamondThreshold > 0 {
		p.grantDiamondThreshold = cfg.Approval.GrantDiamondThreshold
	}
	if cfg.Approval.GrantExpThreshold > 0 {
		p.grantExpThreshold = cfg.Approval.GrantExpThreshold
	}
	if cfg.Approval.GrantItemThreshold > 0 {
		p.grantItemThreshold = cfg.Approval.GrantItemThreshold
	}
	if cfg.Approval.RefundAlways != nil {
		p.refundAlways = *cfg.Approval.RefundAlways
	}
	if cfg.Approval.ConfigChangeAlways != nil {
		p.configChangeAlways = *cfg.Approval.ConfigChangeAlways
	}
	return p
}

// defaultPolicy 返回未注入配置时使用的安全默认策略。
func defaultPolicy() adminPolicy { return buildAdminPolicy(config.AdminConfig{}) }

// needGrantApproval 判断发奖请求是否超过任一阈值。
func (p adminPolicy) needGrantApproval(gold, diamond, exp, maxItemCount int64) bool {
	return gold > p.grantGoldThreshold || diamond > p.grantDiamondThreshold ||
		exp > p.grantExpThreshold || maxItemCount > p.grantItemThreshold
}

// needMailApproval 判断发邮件附带奖励是否超过任一阈值。
func (p adminPolicy) needMailApproval(gold, diamond, itemCount int64) bool {
	return gold > p.grantGoldThreshold || diamond > p.grantDiamondThreshold ||
		itemCount > p.grantItemThreshold
}

// operatorName 返回审计请求中的操作人名称，空值回退默认静态 token 标识。
func operatorName(meta *adminv1.AuditMeta) string {
	if meta == nil {
		return defaultOperator
	}
	if name := strings.TrimSpace(meta.GetOperator()); name != "" {
		return name
	}
	return defaultOperator
}

// operatorID 返回审计请求中的管理员 ID；静态 token 与未认证内部调用为 0。
func operatorID(meta *adminv1.AuditMeta) int64 {
	if meta == nil || meta.GetOperatorId() < 0 {
		return 0
	}
	return meta.GetOperatorId()
}
