package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/internal/admin/model"
)

// setupApprovalFixture 初始化 RBAC、初始超管与审批员账号，并返回可登录的会话资料。
func setupApprovalFixture(t *testing.T) (*testDeps, *adminv1.AdminProfile, *adminv1.AdminProfile, *adminv1.AdminProfile) {
	t.Helper()
	d := newTestDeps(t)
	ctx := context.Background()
	if err := d.svc.InitRBAC(ctx); err != nil {
		t.Fatalf("init rbac: %v", err)
	}
	if err := d.svc.BootstrapAdmin(ctx, "root", "root-pass-001"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, root := loginAdmin(t, d, "root", "root-pass-001")
	createAdminWithRole(t, d, root, "reviewer1", "reviewer-pass-1", "reviewer")
	_, reviewer := loginAdmin(t, d, "reviewer1", "reviewer-pass-1")
	createAdminWithRole(t, d, root, "support1", "support-pass-1", "support")
	_, support := loginAdmin(t, d, "support1", "support-pass-1")
	return d, root, reviewer, support
}

// TestGrantRewardApprovalFlow 验证大额发奖审批阈值严格大于、冻结参数执行、不可自批、幂等执行与审计关联。
func TestGrantRewardApprovalFlow(t *testing.T) {
	d, root, reviewer, _ := setupApprovalFixture(t)
	ctx := context.Background()
	d.seedAccount(t, 1001)
	d.seedAccount(t, 2002)
	rootMeta := adminMeta(root)

	// 阈值恰好等于默认阈值不需要审批（严格大于才触发）
	thresholdReply, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: defaultGrantGoldThreshold, BizId: "biz-at-threshold", Audit: rootMeta,
	})
	if err != nil || !thresholdReply.GetOk() || thresholdReply.GetApprovalRequired() {
		t.Fatalf("at-threshold grant = %+v err=%v", thresholdReply, err)
	}
	creditsBefore := len(d.wallet.credits)

	// 超过阈值：仅创建审批单，不执行任何下游写入
	bigGold := defaultGrantGoldThreshold + 100
	req := &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, Diamond: 7, Exp: 9,
		Items: []*adminv1.RewardItem{{ItemId: 2, Count: 3}},
		BizId: "biz-big-1", Audit: rootMeta,
	}
	pending, err := d.svc.GrantReward(ctx, req)
	if err != nil || pending.GetOk() || !pending.GetApprovalRequired() || pending.GetApprovalId() == "" {
		t.Fatalf("big grant pending = %+v err=%v", pending, err)
	}
	if len(d.wallet.credits) != creditsBefore || len(d.player.rewards) != 0 || len(d.inv.adds) != 0 {
		t.Fatalf("pending approval must not execute downstream: credits=%d rewards=%d items=%d",
			len(d.wallet.credits), len(d.player.rewards), len(d.inv.adds))
	}
	approvalID := pending.GetApprovalId()

	// 同 biz_id 同参数重复申请幂等返回同一审批单
	again, err := d.svc.GrantReward(ctx, req)
	if err != nil || again.GetApprovalId() != approvalID {
		t.Fatalf("duplicate request approval = %+v err=%v", again, err)
	}
	// 同 biz_id 不同参数被拒绝，防止复用业务幂等键绕过原冻结金额
	if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold + 1, BizId: "biz-big-1", Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("same biz_id different payload want FailedPrecondition, got %v", err)
	}

	// 申请人与审批人不能相同
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("self approve want PermissionDenied, got %v", err)
	}
	// 未批准的审批单不能直接执行
	if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-big-1", ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("execute pending approval want FailedPrecondition, got %v", err)
	}

	approved, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Comment: "复核通过", Audit: adminMeta(reviewer),
	})
	if err != nil || approved.GetStatus() != model.ApprovalApproved ||
		approved.GetApprover() != "reviewer1" || approved.GetApproverId() != reviewer.GetId() ||
		approved.GetPayloadJson() == "" {
		t.Fatalf("approve result = %+v err=%v", approved, err)
	}
	// 重复批准在条件更新下失败
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Audit: adminMeta(reviewer),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second approve want FailedPrecondition, got %v", err)
	}

	// 执行时故意传入被篡改的金额与目标玩家，实际必须只使用冻结参数（1001 / bigGold）
	executed, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 2002, Gold: 999999999, BizId: "biz-big-1", ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil {
		t.Fatalf("execute approved grant: %v", err)
	}
	if !executed.GetOk() || executed.GetGold() != bigGold || executed.GetApprovalId() != approvalID ||
		len(executed.GetItems()) != 1 || executed.GetItems()[0].GetItemId() != 2 || executed.GetItems()[0].GetCount() != 3 {
		t.Fatalf("executed grant = %+v", executed)
	}
	// 验证下游收到的是冻结参数
	var foundGold bool
	for _, c := range d.wallet.credits[creditsBefore:] {
		if c.GetPlayerId() == 1001 && c.GetAmount() == bigGold && c.GetBizType() == adminGrantBizType {
			foundGold = true
		}
		if c.GetPlayerId() == 2002 {
			t.Fatalf("tampered target player reached wallet: %+v", c)
		}
	}
	if !foundGold {
		t.Fatalf("frozen gold credit not found in %+v", d.wallet.credits[creditsBefore:])
	}
	for _, it := range d.inv.adds {
		if it.GetPlayerId() != 1001 || it.GetItemId() != 2 || it.GetCount() != 3 {
			t.Fatalf("inventory add not using frozen payload: %+v", it)
		}
	}

	// 审批单置为 executed 并写 result_json 快照
	detail, err := d.svc.GetApproval(ctx, &adminv1.GetApprovalRequest{
		ApprovalId: approvalID, Audit: adminMeta(reviewer),
	})
	if err != nil || detail.GetStatus() != model.ApprovalExecuted || detail.GetExecutedAt() == 0 {
		t.Fatalf("executed approval detail = %+v err=%v", detail, err)
	}
	var row model.Approval
	if err := d.db.Where("approval_id = ?", approvalID).Take(&row).Error; err != nil {
		t.Fatalf("load approval row: %v", err)
	}
	if row.ResultJSON == "" || row.PayloadHash != payloadHash(row.PayloadJSON) || row.RequestedByID != root.GetId() {
		t.Fatalf("approval row snapshot unexpected: %+v", row)
	}

	// 同 approval_id 重放返回同一结果，不再重复调用下游
	creditsAfter := len(d.wallet.credits)
	replayed, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-big-1", ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !replayed.GetOk() || replayed.GetGold() != bigGold || len(d.wallet.credits) != creditsAfter {
		t.Fatalf("replayed execute = %+v err=%v credits=%d", replayed, err, len(d.wallet.credits)-creditsAfter)
	}
	// 已执行审批单不能再次批准
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Audit: adminMeta(reviewer),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("approve executed want FailedPrecondition, got %v", err)
	}

	// 审计记录真实操作人与 approval_id
	var successAudit model.AuditLog
	if err := d.db.Where("action = ? AND result = ? AND approval_id = ?", "grant_reward", auditResultSuccess, approvalID).
		Order("id DESC").Take(&successAudit).Error; err != nil {
		t.Fatalf("load grant audit: %v", err)
	}
	if successAudit.Operator != "root" || successAudit.OperatorID != root.GetId() || successAudit.ApprovalID != approvalID {
		t.Fatalf("grant audit = %+v", successAudit)
	}
}

// TestApprovalFailureRetryAndRejectCancel 验证执行失败保持 approved 可重试、驳回/取消/过期状态机与权限。
func TestApprovalFailureRetryAndRejectCancel(t *testing.T) {
	d, root, reviewer, support := setupApprovalFixture(t)
	ctx := context.Background()
	d.seedAccount(t, 1001)
	rootMeta := adminMeta(root)
	bigGold := defaultGrantGoldThreshold + 50

	// 1) 执行失败保持 approved 并记录错误，修复后同 approval_id 重试成功
	pending, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-retry", Audit: rootMeta,
	})
	if err != nil {
		t.Fatalf("create pending: %v", err)
	}
	approvalID := pending.GetApprovalId()
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: approvalID, Audit: adminMeta(reviewer),
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	d.wallet.err = errors.New("wallet temporarily down")
	if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-retry", ApprovalId: approvalID, Audit: rootMeta,
	}); status.Code(err) != codes.Unavailable {
		t.Fatalf("wallet failure want Unavailable, got %v", err)
	}
	var row model.Approval
	if err := d.db.Where("approval_id = ?", approvalID).Take(&row).Error; err != nil {
		t.Fatalf("load approval: %v", err)
	}
	if row.Status != model.ApprovalApproved || row.ErrorMessage == "" || row.ResultJSON != "" {
		t.Fatalf("failed execution must keep approved with error: %+v", row)
	}
	d.wallet.err = nil
	retried, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-retry", ApprovalId: approvalID, Audit: rootMeta,
	})
	if err != nil || !retried.GetOk() {
		t.Fatalf("retry execution = %+v err=%v", retried, err)
	}
	if err := d.db.Where("approval_id = ?", approvalID).Take(&row).Error; err != nil || row.Status != model.ApprovalExecuted || row.ResultJSON == "" {
		t.Fatalf("retried approval row = %+v err=%v", row, err)
	}

	// 2) 驳回后不可执行、不可再批准；审批人不能复核自己的申请
	mailPending, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{
		PlayerId: 1001, Title: "大额补偿", Gold: bigGold, BizId: "biz-mail-big", Audit: rootMeta,
	})
	if err != nil || !mailPending.GetApprovalRequired() {
		t.Fatalf("big mail pending = %+v err=%v", mailPending, err)
	}
	if _, err := d.svc.RejectApproval(ctx, &adminv1.RejectApprovalRequest{
		ApprovalId: mailPending.GetApprovalId(), Comment: "驳回", Audit: rootMeta,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reject own request want PermissionDenied, got %v", err)
	}
	// support 无 approval:review 权限
	if _, err := d.svc.RejectApproval(ctx, &adminv1.RejectApprovalRequest{
		ApprovalId: mailPending.GetApprovalId(), Audit: adminMeta(support),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support reject want PermissionDenied, got %v", err)
	}
	rejected, err := d.svc.RejectApproval(ctx, &adminv1.RejectApprovalRequest{
		ApprovalId: mailPending.GetApprovalId(), Comment: "参数有误", Audit: adminMeta(reviewer),
	})
	if err != nil || rejected.GetStatus() != model.ApprovalRejected {
		t.Fatalf("reject = %+v err=%v", rejected, err)
	}
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: mailPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("approve rejected want FailedPrecondition, got %v", err)
	}
	if _, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{
		PlayerId: 1001, Title: "大额补偿", Gold: bigGold, BizId: "biz-mail-big",
		ApprovalId: mailPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("execute rejected approval want FailedPrecondition, got %v", err)
	}

	// 3) 取消：support 不是申请人且无审批权限，拒绝；申请人本人可取消；重复取消失败
	cancelPending, err := d.svc.SendMail(ctx, &adminv1.SendPlayerMailRequest{
		PlayerId: 1001, Title: "待取消", Gold: bigGold, BizId: "biz-mail-cancel", Audit: rootMeta,
	})
	if err != nil {
		t.Fatalf("create cancel pending: %v", err)
	}
	if _, err := d.svc.CancelApproval(ctx, &adminv1.CancelApprovalRequest{
		ApprovalId: cancelPending.GetApprovalId(), Audit: adminMeta(support),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support cancel want PermissionDenied, got %v", err)
	}
	cancelled, err := d.svc.CancelApproval(ctx, &adminv1.CancelApprovalRequest{
		ApprovalId: cancelPending.GetApprovalId(), Comment: "撤销申请", Audit: rootMeta,
	})
	if err != nil || cancelled.GetStatus() != model.ApprovalCancelled {
		t.Fatalf("cancel = %+v err=%v", cancelled, err)
	}
	if _, err := d.svc.CancelApproval(ctx, &adminv1.CancelApprovalRequest{
		ApprovalId: cancelPending.GetApprovalId(), Audit: rootMeta,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second cancel want FailedPrecondition, got %v", err)
	}

	// 4) 过期待审批单在查询/审批时被条件置为 expired
	expiring, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
		PlayerId: 1001, Gold: bigGold, BizId: "biz-expire", Audit: rootMeta,
	})
	if err != nil {
		t.Fatalf("create expiring pending: %v", err)
	}
	if err := d.db.Model(&model.Approval{}).
		Where("approval_id = ?", expiring.GetApprovalId()).
		Update("expires_at", time.Now().Add(-time.Minute).Unix()).Error; err != nil {
		t.Fatalf("expire approval: %v", err)
	}
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: expiring.GetApprovalId(), Audit: adminMeta(reviewer),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("approve expired want FailedPrecondition, got %v", err)
	}
	expiredDetail, err := d.svc.GetApproval(ctx, &adminv1.GetApprovalRequest{
		ApprovalId: expiring.GetApprovalId(), Audit: adminMeta(reviewer),
	})
	if err != nil || expiredDetail.GetStatus() != model.ApprovalExpired {
		t.Fatalf("expired detail = %+v err=%v", expiredDetail, err)
	}
}

// TestApprovalListFiltersAndPermissions 验证审批列表筛选/游标分页与权限拒绝。
func TestApprovalListFiltersAndPermissions(t *testing.T) {
	d, root, reviewer, support := setupApprovalFixture(t)
	ctx := context.Background()
	d.seedAccount(t, 1001)
	rootMeta := adminMeta(root)
	bigGold := defaultGrantGoldThreshold + 1

	for _, biz := range []string{"biz-list-1", "biz-list-2"} {
		if _, err := d.svc.GrantReward(ctx, &adminv1.GrantRewardRequest{
			PlayerId: 1001, Gold: bigGold, BizId: biz, Audit: rootMeta,
		}); err != nil {
			t.Fatalf("create %s: %v", biz, err)
		}
	}
	// support 有 approval:read，可查列表与详情
	page1, err := d.svc.ListApprovals(ctx, &adminv1.ListApprovalsRequest{
		Status: model.ApprovalPending, Action: actionGrantReward, RequestedBy: "root",
		Limit: 1, Audit: adminMeta(support),
	})
	if err != nil || len(page1.GetApprovals()) != 1 || !page1.GetHasMore() || page1.GetNextBeforeId() == 0 {
		t.Fatalf("approval page1 = %+v err=%v", page1, err)
	}
	page2, err := d.svc.ListApprovals(ctx, &adminv1.ListApprovalsRequest{
		Status: model.ApprovalPending, Action: actionGrantReward, RequestedBy: "root",
		Limit: 1, BeforeId: page1.GetNextBeforeId(), Audit: adminMeta(support),
	})
	if err != nil || len(page2.GetApprovals()) != 1 || page2.GetHasMore() ||
		page2.GetApprovals()[0].GetId() >= page1.GetApprovals()[0].GetId() {
		t.Fatalf("approval page2 = %+v err=%v", page2, err)
	}
	// support 无 approval:review 权限，不能批准
	if _, err := d.svc.ApproveApproval(ctx, &adminv1.ApproveApprovalRequest{
		ApprovalId: page1.GetApprovals()[0].GetApprovalId(), Audit: adminMeta(support),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("support approve want PermissionDenied, got %v", err)
	}
	if _, err := d.svc.ListApprovals(ctx, &adminv1.ListApprovalsRequest{BeforeId: -1, Audit: adminMeta(support)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("negative before_id want InvalidArgument, got %v", err)
	}
	// 审批员可看到完整 payload 与申请人 ID
	detail, err := d.svc.GetApproval(ctx, &adminv1.GetApprovalRequest{
		ApprovalId: page1.GetApprovals()[0].GetApprovalId(), Audit: adminMeta(reviewer),
	})
	if err != nil || detail.GetRequestedById() != root.GetId() || detail.GetRequestedBy() != "root" || detail.GetPayloadJson() == "" {
		t.Fatalf("approval detail = %+v err=%v", detail, err)
	}
	if _, err := d.svc.GetApproval(ctx, &adminv1.GetApprovalRequest{Audit: adminMeta(reviewer)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing approval_id want InvalidArgument, got %v", err)
	}
	if _, err := d.svc.GetApproval(ctx, &adminv1.GetApprovalRequest{ApprovalId: "AP-missing", Audit: adminMeta(reviewer)}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing approval want NotFound, got %v", err)
	}
}
