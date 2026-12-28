package handler

import (
	"github.com/gin-gonic/gin"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// ListAdminApprovals 按状态/动作/申请人筛选审批单，主键倒序游标分页。
func (h *Handlers) ListAdminApprovals(c *gin.Context) {
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	beforeID, err := parseOptionalInt64(c.Query("before_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid before_id")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.ListApprovals(c.Request.Context(), &adminv1.ListApprovalsRequest{
		Status:      c.Query("status"),
		Action:      c.Query("action"),
		RequestedBy: c.Query("requested_by"),
		Limit:       limit,
		BeforeId:    beforeID,
		Audit:       adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	items := make([]gin.H, 0, len(resp.GetApprovals()))
	for _, a := range resp.GetApprovals() {
		items = append(items, adminApprovalJSON(a))
	}
	httpx.OK(c, gin.H{
		"approvals":      items,
		"has_more":       resp.GetHasMore(),
		"next_before_id": resp.GetNextBeforeId(),
	})
}

// GetAdminApproval 按审批单号查询审批详情。
func (h *Handlers) GetAdminApproval(c *gin.Context) {
	approvalID := c.Param("approval_id")
	if approvalID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid approval_id")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	resp, err := h.Admin.GetApproval(c.Request.Context(), &adminv1.GetApprovalRequest{
		ApprovalId: approvalID, Audit: adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminApprovalJSON(resp))
}

type adminApprovalDecisionReq struct {
	Comment string `json:"comment"`
}

// ApproveAdminApproval 批准待审批单；申请人不能审批自己的申请（由 admin 服务强制校验）。
func (h *Handlers) ApproveAdminApproval(c *gin.Context) {
	h.decideAdminApproval(c, "approve")
}

// RejectAdminApproval 驳回待审批单。
func (h *Handlers) RejectAdminApproval(c *gin.Context) {
	h.decideAdminApproval(c, "reject")
}

// CancelAdminApproval 取消待审批单，仅申请人或审批员可操作。
func (h *Handlers) CancelAdminApproval(c *gin.Context) {
	h.decideAdminApproval(c, "cancel")
}

// decideAdminApproval 统一处理批准/驳回/取消的请求体解析与响应转换。
func (h *Handlers) decideAdminApproval(c *gin.Context, decision string) {
	approvalID := c.Param("approval_id")
	if approvalID == "" {
		httpx.Fail(c, errcode.InvalidArgument, "invalid approval_id")
		return
	}
	var req adminApprovalDecisionReq
	if err := bindOptionalJSON(c, &req); err != nil {
		httpx.Fail(c, errcode.InvalidArgument, err.Error())
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	audit := adminAuditMeta(c)
	var (
		resp *adminv1.ApprovalInfo
		err  error
	)
	switch decision {
	case "approve":
		resp, err = h.Admin.ApproveApproval(c.Request.Context(), &adminv1.ApproveApprovalRequest{
			ApprovalId: approvalID, Comment: req.Comment, Audit: audit,
		})
	case "reject":
		resp, err = h.Admin.RejectApproval(c.Request.Context(), &adminv1.RejectApprovalRequest{
			ApprovalId: approvalID, Comment: req.Comment, Audit: audit,
		})
	default:
		resp, err = h.Admin.CancelApproval(c.Request.Context(), &adminv1.CancelApprovalRequest{
			ApprovalId: approvalID, Comment: req.Comment, Audit: audit,
		})
	}
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, adminApprovalJSON(resp))
}
