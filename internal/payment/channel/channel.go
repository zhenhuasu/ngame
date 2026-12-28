// Package channel 定义支付渠道抽象与 Mock 渠道实现。
//
// 业务层只依赖 Channel 接口：接入真实渠道时新增实现并在启动时按配置选择，
// 无需修改订单状态机与回调幂等逻辑。
package channel

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
)

// Channel 是支付渠道需要提供的能力。
type Channel interface {
	// Name 返回渠道标识，写入订单便于对账。
	Name() string
	// Sign 生成回调签名（Mock 渠道由服务端用来模拟渠道回调）。
	Sign(orderID string, amount int64) string
	// Verify 校验回调签名，失败返回错误。
	Verify(orderID string, amount int64, signature string) error
}

// OrderCloser 是渠道可选的关单能力；未实现时 payment 服务对关单请求 fail-closed。
type OrderCloser interface {
	// CloseOrder 关闭渠道侧未支付订单，需幂等，重复调用返回成功。
	CloseOrder(orderID string) error
}

// OrderRefunder 是渠道可选的退款能力；未实现时 payment 服务拒绝退款而非假装成功。
type OrderRefunder interface {
	// RefundOrder 按商户退款单号幂等退回渠道资金，返回渠道退款流水号。
	RefundOrder(orderID, refundID string, amount int64) (string, error)
}

// Mock 是本地联调用的 Mock 渠道，使用 HMAC-SHA256 模拟渠道验签。
type Mock struct {
	secret string
}

// NewMock 创建 Mock 渠道。
func NewMock(secret string) *Mock {
	return &Mock{secret: secret}
}

// Name 返回渠道名。
func (m *Mock) Name() string { return "mock" }

// Sign 对 orderID:amount 做 HMAC-SHA256 并返回十六进制签名。
func (m *Mock) Sign(orderID string, amount int64) string {
	mac := hmac.New(sha256.New, []byte(m.secret))
	mac.Write([]byte(orderID + ":" + strconv.FormatInt(amount, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify 恒定时间比较签名，避免时序侧信道。
func (m *Mock) Verify(orderID string, amount int64, signature string) error {
	if signature == "" {
		return errors.New("empty signature")
	}
	expected := m.Sign(orderID, amount)
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return errors.New("signature mismatch")
	}
	return nil
}

// CloseOrder 幂等关闭 Mock 渠道订单；Mock 无真实渠道状态，固定返回成功。
func (m *Mock) CloseOrder(_ string) error { return nil }

// RefundOrder 幂等返回 Mock 退款流水号；相同 refundID 重复调用返回同一流水号。
func (m *Mock) RefundOrder(orderID, refundID string, _ int64) (string, error) {
	return "mock-refund:" + refundID, nil
}
