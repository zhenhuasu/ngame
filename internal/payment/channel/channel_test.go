package channel

import "testing"

// TestMockVerify 验证 Mock 渠道签名的正确性、篡改拒绝与空签名拒绝。
func TestMockVerify(t *testing.T) {
	m := NewMock("secret")
	sig := m.Sign("order-1", 600)
	if err := m.Verify("order-1", 600, sig); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := m.Verify("order-1", 601, sig); err == nil {
		t.Fatal("amount tampering should fail verification")
	}
	if err := m.Verify("order-2", 600, sig); err == nil {
		t.Fatal("order tampering should fail verification")
	}
	if err := m.Verify("order-1", 600, ""); err == nil {
		t.Fatal("empty signature should fail")
	}
	if err := m.Verify("order-1", 600, sig+"x"); err == nil {
		t.Fatal("tampered signature should fail")
	}
}
