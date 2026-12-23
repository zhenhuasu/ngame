// Package maintenance 提供大表分批清理任务。
//
// 在线库直接执行大 DELETE 会造成长事务、锁等待与主从延迟；这里统一采用
// "DELETE ... LIMIT batch + 暂停" 的循环方式，把单次删除拆成多个小事务。
// 保留时长均来自配置且默认 0（不清理），避免误删审计或幂等依据数据。
package maintenance

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

var identPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Task 描述一个按时间列分批清理的维护任务。
type Task struct {
	Name       string        // 日志标识
	Table      string        // 表名（仅允许字母/数字/下划线）
	TimeColumn string        // 时间列名，删除早于 now-OlderThan 的行
	ExtraWhere string        // 额外静态条件（代码内写死，例如 status='published'）
	OlderThan  time.Duration // <=0 表示禁用该任务
	BatchSize  int           // 每批删除行数，默认 1000
	Pause      time.Duration // 批次间隔，默认 100ms
	Interval   time.Duration // 执行周期，默认 10 分钟
}

// DeleteBefore 分批删除某表中时间列早于 before 的行，直到清理完或 ctx 结束。
// 返回总共删除的行数。表名/列名经过白名单字符校验，避免 SQL 拼接注入。
func DeleteBefore(ctx context.Context, db *gorm.DB, task Task, before time.Time) (int64, error) {
	if !identPattern.MatchString(task.Table) || !identPattern.MatchString(task.TimeColumn) {
		return 0, fmt.Errorf("invalid table or column identifier")
	}
	batch := task.BatchSize
	if batch <= 0 {
		batch = 1000
	}
	pause := task.Pause
	if pause <= 0 {
		pause = 100 * time.Millisecond
	}
	query := fmt.Sprintf("DELETE FROM `%s` WHERE `%s` < ?", task.Table, task.TimeColumn)
	if task.ExtraWhere != "" {
		query += " AND " + task.ExtraWhere
	}
	query += fmt.Sprintf(" LIMIT %d", batch)

	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res := db.WithContext(ctx).Exec(query, before)
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if res.RowsAffected < int64(batch) {
			return total, nil
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return total, ctx.Err()
		case <-timer.C:
		}
	}
}

// Run 为每个启用（OlderThan>0）的任务启动后台循环，直到 ctx 结束。
// 任务会立即执行一次，便于服务滚动发布后及时清理历史积压。
func Run(ctx context.Context, db *gorm.DB, tasks []Task, logger *zap.Logger) {
	if logger == nil {
		logger = zap.NewNop()
	}
	for _, t := range tasks {
		if t.OlderThan <= 0 {
			continue
		}
		if !identPattern.MatchString(t.Table) || !identPattern.MatchString(t.TimeColumn) {
			logger.Warn("skip maintenance task with invalid identifier", zap.String("task", t.Name))
			continue
		}
		task := t
		go func() {
			interval := task.Interval
			if interval <= 0 {
				interval = 10 * time.Minute
			}
			clean := func() {
				before := time.Now().Add(-task.OlderThan)
				n, err := DeleteBefore(ctx, db, task, before)
				if err != nil && ctx.Err() == nil {
					logger.Warn("maintenance cleanup failed", zap.String("task", task.Name), zap.Error(err))
					return
				}
				if n > 0 {
					logger.Info("maintenance cleanup done",
						zap.String("task", task.Name),
						zap.String("table", task.Table),
						zap.Int64("deleted", n))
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
		}()
	}
}
