package broker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// captureBroker 保存最后一次 Subscribe 的元信息与 handler，供单测直接驱动消息。
type captureBroker struct {
	subject string
	group   string
	handler func(context.Context, []byte) error
}

func (b *captureBroker) Publish(context.Context, string, string, []byte) error { return nil }

func (b *captureBroker) Subscribe(_ context.Context, subject, group string, handler func(context.Context, []byte) error) error {
	b.subject = subject
	b.group = group
	b.handler = handler
	return nil
}

func (b *captureBroker) Close() {}

type testEvent struct {
	PlayerID int64 `json:"player_id"`
}

// TestSubscribeJSON 验证合法 JSON 交给业务 handler，handler 错误原样返回触发重试。
func TestSubscribeJSON(t *testing.T) {
	b := &captureBroker{}
	var got testEvent
	handlerErr := errors.New("business failed")
	err := SubscribeJSON(context.Background(), b, "test.subject", "test-group", zap.NewNop(),
		func(_ context.Context, evt testEvent) error {
			got = evt
			return handlerErr
		})
	if err != nil {
		t.Fatalf("SubscribeJSON register: %v", err)
	}
	if b.subject != "test.subject" || b.group != "test-group" || b.handler == nil {
		t.Fatalf("subscribe metadata unexpected: %+v", b)
	}
	if err := b.handler(context.Background(), []byte(`{"player_id":42}`)); !errors.Is(err, handlerErr) {
		t.Fatalf("handler error=%v want %v", err, handlerErr)
	}
	if got.PlayerID != 42 {
		t.Fatalf("decoded player_id=%d want 42", got.PlayerID)
	}
}

// TestSubscribeJSONInvalidAck 验证非法 JSON 记录日志并返回 nil 确认消息，避免无限重投阻塞分区。
func TestSubscribeJSONInvalidAck(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	b := &captureBroker{}
	called := false
	if err := SubscribeJSON(context.Background(), b, "test.subject", "test-group", zap.New(core),
		func(context.Context, testEvent) error {
			called = true
			return nil
		}); err != nil {
		t.Fatalf("SubscribeJSON register: %v", err)
	}
	if err := b.handler(context.Background(), []byte(`{`)); err != nil {
		t.Fatalf("invalid json should be acked with nil, got %v", err)
	}
	if called {
		t.Fatal("handler should not run for invalid json")
	}
	entries := logs.All()
	if len(entries) != 1 || !strings.Contains(entries[0].Message, "decode test.subject") {
		t.Fatalf("decode log unexpected: %+v", entries)
	}
}
