package opsauth

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
)

// fakeAdminClient 记录鉴权与审计请求并允许注入错误。
type fakeAdminClient struct {
	adminv1.AdminClient
	authReqs   []*adminv1.AuthorizeAdminRequest
	auditReqs  []*adminv1.RecordAuditRequest
	authOK     bool
	authErr    error
	auditErr   error
	auditCtxOk bool
}

func (f *fakeAdminClient) AuthorizeAdmin(_ context.Context, req *adminv1.AuthorizeAdminRequest, _ ...grpc.CallOption) (*adminv1.AuthorizeAdminReply, error) {
	f.authReqs = append(f.authReqs, req)
	if f.authErr != nil {
		return nil, f.authErr
	}
	return &adminv1.AuthorizeAdminReply{Ok: f.authOK}, nil
}

func (f *fakeAdminClient) RecordAudit(ctx context.Context, req *adminv1.RecordAuditRequest, _ ...grpc.CallOption) (*adminv1.RecordAuditReply, error) {
	// 审计调用必须脱离请求取消上下文，并带有超时 deadline。
	_, hasDeadline := ctx.Deadline()
	f.auditCtxOk = ctx.Err() == nil && hasDeadline
	f.auditReqs = append(f.auditReqs, req)
	if f.auditErr != nil {
		return nil, f.auditErr
	}
	return &adminv1.RecordAuditReply{Id: 1}, nil
}

// TestAuthorizeBehavior 验证 operator_id=0 放行、无客户端/鉴权失败/成功对应状态码保持一致。
func TestAuthorizeBehavior(t *testing.T) {
	client := &fakeAdminClient{authOK: true}
	a := New(client, zap.NewNop(), "social")
	if err := a.Authorize(context.Background(), 0, "ops", "social:write"); err != nil {
		t.Fatalf("operator_id=0 should allow, got %v", err)
	}
	if len(client.authReqs) != 0 {
		t.Fatalf("operator_id=0 should not call admin, got %d", len(client.authReqs))
	}
	if err := a.Authorize(context.Background(), 10, "alice", "social:write"); err != nil {
		t.Fatalf("authorized request failed: %v", err)
	}
	if len(client.authReqs) != 1 || client.authReqs[0].GetOperatorId() != 10 ||
		client.authReqs[0].GetOperator() != "alice" || client.authReqs[0].GetPermission() != "social:write" {
		t.Fatalf("unexpected auth request: %+v", client.authReqs)
	}
	// 显式 ok=false 与远程 PermissionDenied 均映射为带权限名的 PermissionDenied。
	client.authOK = false
	if err := a.Authorize(context.Background(), 10, "alice", "social:write"); status.Code(err) != codes.PermissionDenied ||
		status.Convert(err).Message() != "permission social:write required" {
		t.Fatalf("ok=false want PermissionDenied with permission, got %v", err)
	}
	client.authErr = status.Error(codes.PermissionDenied, "denied")
	if err := a.Authorize(context.Background(), 10, "alice", "social:read"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("remote PermissionDenied want PermissionDenied, got %v", err)
	}
	client.authErr = errors.New("admin down")
	if err := a.Authorize(context.Background(), 10, "alice", "social:read"); status.Code(err) != codes.Unavailable {
		t.Fatalf("remote error want Unavailable, got %v", err)
	}
	// admin 客户端缺失时携带管理员身份必须拒绝，不能静默放行。
	missing := New(nil, zap.NewNop(), "social")
	if err := missing.Authorize(context.Background(), 10, "alice", "social:write"); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing admin client want Unavailable, got %v", err)
	}
}

// TestAuditFieldsAndFailureTolerance 验证审计字段、参数 JSON、失败摘要与错误容忍、脱离取消行为。
func TestAuditFieldsAndFailureTolerance(t *testing.T) {
	client := &fakeAdminClient{}
	a := New(client, zap.NewNop(), "arena")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.Audit(ctx, AuditEntry{
		Action: "arena.season.create", TargetType: "arena_season", TargetID: 7,
		Operator: "alice", OperatorID: 10, RequestID: "req-1",
		Params: map[string]any{"name": "S1"},
		Err:    status.Error(codes.InvalidArgument, "bad input"),
	})
	if len(client.auditReqs) != 1 {
		t.Fatalf("audit should be recorded once, got %d", len(client.auditReqs))
	}
	if !client.auditCtxOk {
		t.Fatal("audit must use context.WithoutCancel with deadline even if request ctx canceled")
	}
	req := client.auditReqs[0]
	if req.GetAction() != "arena.season.create" || req.GetTargetType() != "arena_season" ||
		req.GetTargetId() != 7 || req.GetOperator() != "alice" || req.GetOperatorId() != 10 ||
		req.GetRequestId() != "req-1" || req.GetResult() != "failed" ||
		req.GetErrorMessage() == "" || req.GetParamsJson() != `{"name":"S1"}` {
		t.Fatalf("unexpected audit fields: %+v", req)
	}

	// 成功操作：无 saprams 时 params_json 为 {}，result=success，error_message 为空。
	a.Audit(context.Background(), AuditEntry{Action: "arena.season.status", TargetType: "arena_season", TargetID: 8})
	okReq := client.auditReqs[1]
	if okReq.GetResult() != "success" || okReq.GetErrorMessage() != "" || okReq.GetParamsJson() != "{}" {
		t.Fatalf("unexpected success audit: %+v", okReq)
	}

	// 审计远程失败只记日志，不 panic、不返回错误、不影响调用方。
	client.auditErr = errors.New("admin down")
	start := time.Now()
	a.Audit(context.Background(), AuditEntry{Action: "arena.season.settle"})
	if time.Since(start) > time.Second {
		t.Fatal("audit failure should return promptly")
	}
	// client 缺失时直接跳过，不 panic。
	New(nil, nil, "arena").Audit(context.Background(), AuditEntry{Action: "noop"})
}
