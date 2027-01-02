package service

import (
	"context"
	"time"

	"go.uber.org/zap"
)

const (
	// globalClaimCleanupMailBatch 是单次从 global_mail 读取的过期邮件数。
	// 每批对应一次跨分片删除，限制批量可避免长事务与集中广播。
	globalClaimCleanupMailBatch = 500
	// globalClaimCleanupInterval 是后台清理任务的执行周期，与 pkg/maintenance 默认值一致。
	globalClaimCleanupInterval = 10 * time.Minute
)

// CleanupExpiredGlobalClaims 删除过期时间早于 cutoff（Unix 秒）的全服邮件领取/已读状态。
//
// 不能直接按 global_mail_claim.updated_at 清理：仍在有效期内的邮件被删除领取状态后，
// 玩家会看到“未领取”并重新触发领取流程，破坏已读与幂等展示。
// 因此先按 global_mail.expire_at 找出已过期邮件，再只删除这些邮件对应的 claim 行。
func (s *Service) CleanupExpiredGlobalClaims(ctx context.Context, cutoff int64) (int64, error) {
	if s.repo == nil || cutoff <= 0 {
		return 0, nil
	}
	var afterID int64
	var totalDeleted int64
	for {
		if err := ctx.Err(); err != nil {
			return totalDeleted, err
		}
		ids, err := s.repo.ExpiredGlobalMailIDs(ctx, cutoff, afterID, globalClaimCleanupMailBatch)
		if err != nil {
			return totalDeleted, err
		}
		if len(ids) == 0 {
			return totalDeleted, nil
		}
		deleted, err := s.repo.DeleteGlobalClaimsByMailIDs(ctx, ids)
		if err != nil {
			return totalDeleted, err
		}
		totalDeleted += deleted
		afterID = ids[len(ids)-1]
		if len(ids) < globalClaimCleanupMailBatch {
			return totalDeleted, nil
		}
	}
}

// CleanupExpiredClaimsOnce 按保留天数执行一轮过期全服邮件领取状态清理。
//
// retentionDays <= 0 时直接返回（默认禁用）；返回错误供 WorkerGroup 记录连续失败，
// 单次失败不会影响下一次周期重试。
func (s *Service) CleanupExpiredClaimsOnce(ctx context.Context, retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour).Unix()
	n, err := s.CleanupExpiredGlobalClaims(ctx, cutoff)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("cleanup expired global mail claims failed", zap.Error(err))
		}
		return n, err
	}
	if n > 0 {
		s.logger.Info("cleanup expired global mail claims done", zap.Int64("deleted", n))
	}
	return n, nil
}

// RunExpiredClaimCleanup 启动全服邮件领取状态的后台清理循环，直到 ctx 结束。
//
// retentionDays <= 0 时不启动任务（默认禁用，避免误删仍需要的幂等记录）。
// 与 pkg/maintenance 一致：启动后立即执行一次，便于滚动发布后清理积压，
// 之后按 interval 周期执行；单次失败只记日志，不中断后续周期。
func (s *Service) RunExpiredClaimCleanup(ctx context.Context, retentionDays int, interval time.Duration, logger *zap.Logger) {
	if retentionDays <= 0 {
		return
	}
	if interval <= 0 {
		interval = globalClaimCleanupInterval
	}
	if logger == nil {
		logger = s.logger
	}
	retention := time.Duration(retentionDays) * 24 * time.Hour
	clean := func() {
		cutoff := time.Now().Add(-retention).Unix()
		n, err := s.CleanupExpiredGlobalClaims(ctx, cutoff)
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("cleanup expired global mail claims failed", zap.Error(err))
			}
			return
		}
		if n > 0 {
			logger.Info("cleanup expired global mail claims done", zap.Int64("deleted", n))
		}
	}
	clean()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			clean()
		}
	}
}
