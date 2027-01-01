package errs

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestInternalReturnsSafeStatusAndLogsCause 验证对外只返回公开消息，
// 服务端日志包含原始 error、method 与 trace_id。
func TestInternalReturnsSafeStatusAndLogsCause(t *testing.T) {
	core, recorded := observer.New(zapcore.ErrorLevel)
	logger := zap.New(core)

	traceID, err := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	if err != nil {
		t.Fatalf("parse trace id: %v", err)
	}
	spanID, err := trace.SpanIDFromHex("0102030405060708")
	if err != nil {
		t.Fatalf("parse span id: %v", err)
	}
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))
	ctx = WithMethod(ctx, "/account.v1.Account/Login")

	cause := errors.New("dial tcp 10.0.0.8:3306: connection refused")
	got := Internal(ctx, logger, "query account failed", cause)

	if status.Code(got) != codes.Internal {
		t.Fatalf("want codes.Internal, got %v", status.Code(got))
	}
	if msg := status.Convert(got).Message(); msg != "query account failed" {
		t.Fatalf("public message must stay unchanged, got %q", msg)
	}
	entries := recorded.All()
	if len(entries) != 1 {
		t.Fatalf("want 1 log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["public_message"] != "query account failed" {
		t.Fatalf("log public_message unexpected: %v", fields)
	}
	if fields["method"] != "/account.v1.Account/Login" {
		t.Fatalf("log method unexpected: %v", fields)
	}
	if fields["trace_id"] != traceID.String() {
		t.Fatalf("log trace_id want %s got %v", traceID, fields["trace_id"])
	}
	if fields["error"] != cause.Error() {
		t.Fatalf("log error want %q got %v", cause.Error(), fields["error"])
	}
	if Method(context.Background()) != "" {
		t.Fatal("empty ctx should have empty method")
	}
}

// TestInternalNilLogger 验证 logger 为 nil 时不 panic，且仍返回相同状态。
func TestInternalNilLogger(t *testing.T) {
	got := Internal(context.Background(), nil, "save failed", errors.New("disk full"))
	if status.Code(got) != codes.Internal || status.Convert(got).Message() != "save failed" {
		t.Fatalf("unexpected status: %v", got)
	}
}
