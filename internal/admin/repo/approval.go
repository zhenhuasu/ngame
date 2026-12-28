package repo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"ngame/internal/admin/model"
)

// ApprovalFilter 是审批单分页查询条件。
type ApprovalFilter struct {
	Status      string
	Action      string
	RequestedBy string
	BeforeID    int64
	Limit       int
}

// GetApprovalByBiz 按 (action, biz_id) 查询审批单；不存在返回 (nil, nil)。
func (r *Repository) GetApprovalByBiz(ctx context.Context, action, bizID string) (*model.Approval, error) {
	var row model.Approval
	err := r.global.WithContext(ctx).
		Where("action = ? AND biz_id = ?", action, bizID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetApprovalByApprovalID 按审批单号查询审批单；不存在返回 (nil, nil)。
func (r *Repository) GetApprovalByApprovalID(ctx context.Context, approvalID string) (*model.Approval, error) {
	var row model.Approval
	err := r.global.WithContext(ctx).Where("approval_id = ?", approvalID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CreateApproval 写入新的待审批单。
func (r *Repository) CreateApproval(ctx context.Context, row *model.Approval) error {
	return r.global.WithContext(ctx).Create(row).Error
}

// ListApprovals 按主键倒序分页查询审批单。
func (r *Repository) ListApprovals(ctx context.Context, f ApprovalFilter) ([]model.Approval, error) {
	q := r.global.WithContext(ctx).Model(&model.Approval{})
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if f.RequestedBy != "" {
		q = q.Where("requested_by = ?", f.RequestedBy)
	}
	if f.BeforeID > 0 {
		q = q.Where("id < ?", f.BeforeID)
	}
	var rows []model.Approval
	err := q.Order("id DESC").Limit(f.Limit).Find(&rows).Error
	return rows, err
}

// TransitionApprovalStatus 条件更新审批单状态，确保并发审批/驳回只有一个成功。
func (r *Repository) TransitionApprovalStatus(ctx context.Context, id int64, fromStatus, toStatus string,
	approver string, approverID int64, comment string, now time.Time) (bool, error) {
	res := r.global.WithContext(ctx).Model(&model.Approval{}).
		Where("id = ? AND status = ?", id, fromStatus).
		Updates(map[string]any{
			"status":           toStatus,
			"approver":         approver,
			"approver_id":      approverID,
			"approval_comment": comment,
			"updated_at":       now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkApprovalExecuted 将已批准审批单标记为已执行并保存结果快照，供重试时返回同一结果。
func (r *Repository) MarkApprovalExecuted(ctx context.Context, id int64, now time.Time, resultJSON string) error {
	return r.global.WithContext(ctx).Model(&model.Approval{}).
		Where("id = ? AND status IN ?", id, []string{model.ApprovalApproved, model.ApprovalExecuted}).
		Updates(map[string]any{
			"status":        model.ApprovalExecuted,
			"executed_at":   now.Unix(),
			"result_json":   resultJSON,
			"error_message": "",
			"updated_at":    now,
		}).Error
}

// SetApprovalError 记录已批准审批单执行失败的错误摘要，保持 approved 允许同一审批单重试。
func (r *Repository) SetApprovalError(ctx context.Context, id int64, errMsg string, now time.Time) error {
	if len(errMsg) > 255 {
		errMsg = errMsg[:255]
	}
	return r.global.WithContext(ctx).Model(&model.Approval{}).
		Where("id = ? AND status = ?", id, model.ApprovalApproved).
		Updates(map[string]any{"error_message": errMsg, "updated_at": now}).Error
}
