package handler

import (
	"encoding/csv"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	adminv1 "ngame/api/gen/go/admin/v1"
	"ngame/pkg/errcode"
	"ngame/pkg/httpx"
)

// auditCSVHeader 是审计导出 CSV 的列顺序；与下游 chunk 字段一一对应。
var auditCSVHeader = []string{
	"id", "action", "target_type", "target_id", "operator", "operator_id",
	"approval_id", "params_json", "result", "error_message",
	"client_ip", "request_id", "created_at",
}

// ExportAdminAuditLogs 以 CSV 流式导出审计日志，避免大结果集一次性占用内存。
//
// 先读取首个 chunk 再写响应头：若 admin 服务在开始流式返回前就报错（如权限/参数错误），
// 仍能按统一 JSON 错误响应返回；流开始后只 flush 不能更改状态码，失败仅记录日志中断导出。
func (h *Handlers) ExportAdminAuditLogs(c *gin.Context) {
	targetID, err := parseOptionalInt64(c.Query("target_id"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid target_id")
		return
	}
	from, err := parseOptionalInt64(c.Query("from"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid from")
		return
	}
	to, err := parseOptionalInt64(c.Query("to"))
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid to")
		return
	}
	limit, err := parseOptionalInt32(c.Query("limit"), 0)
	if err != nil {
		httpx.Fail(c, errcode.InvalidArgument, "invalid limit")
		return
	}
	if h.adminUnavailable(c) {
		return
	}
	stream, err := h.Admin.ExportAuditLogs(c.Request.Context(), &adminv1.AdminExportAuditLogsRequest{
		Action:     c.Query("action"),
		TargetType: c.Query("target_type"),
		TargetId:   targetID,
		From:       from,
		To:         to,
		Limit:      limit,
		Audit:      adminAuditMeta(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			writeAuditCSVHeaders(c)
			w := csv.NewWriter(c.Writer)
			_ = w.Write(auditCSVHeader)
			w.Flush()
			c.Writer.Flush()
			return
		}
		fail(c, err)
		return
	}
	writeAuditCSVHeaders(c)
	w := csv.NewWriter(c.Writer)
	_ = w.Write(auditCSVHeader)
	writeAuditCSVChunk(w, first)
	w.Flush()
	c.Writer.Flush()
	for {
		chunk, rerr := stream.Recv()
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) && h.Logger != nil {
				h.Logger.Warn("audit export stream interrupted", zap.Error(rerr))
			}
			return
		}
		writeAuditCSVChunk(w, chunk)
		w.Flush()
		c.Writer.Flush()
	}
}

// writeAuditCSVHeaders 设置 CSV 响应头；使用 attachment 强制下载避免浏览器直接渲染。
func writeAuditCSVHeaders(c *gin.Context) {
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="audit_logs.csv"`)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Status(http.StatusOK)
}

// writeAuditCSVChunk 将一批审计条目写入 CSV writer。
func writeAuditCSVChunk(w *csv.Writer, chunk *adminv1.AdminAuditLogsChunk) {
	if chunk == nil {
		return
	}
	for _, e := range chunk.GetEntries() {
		_ = w.Write([]string{
			strconv.FormatInt(e.GetId(), 10),
			csvSafeCell(e.GetAction()),
			csvSafeCell(e.GetTargetType()),
			strconv.FormatInt(e.GetTargetId(), 10),
			csvSafeCell(e.GetOperator()),
			strconv.FormatInt(e.GetOperatorId(), 10),
			csvSafeCell(e.GetApprovalId()),
			csvSafeCell(e.GetParamsJson()),
			csvSafeCell(e.GetResult()),
			csvSafeCell(e.GetErrorMessage()),
			csvSafeCell(e.GetClientIp()),
			csvSafeCell(e.GetRequestId()),
			strconv.FormatInt(e.GetCreatedAt(), 10),
		})
	}
}

// csvSafeCell 防止 CSV 公式注入：以 = + - @ 或控制字符开头的文本前置单引号。
// 参数 JSON 以 { 开头不受影响，正常内容保持不变。
func csvSafeCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + strings.ReplaceAll(s, "\x00", "")
	}
	return strings.ReplaceAll(s, "\x00", "")
}
