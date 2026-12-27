// Package audit 提供管理端审计参数的脱敏与截断工具。
//
// 审计日志会长期留存并被运营/排障人员查询，因此必须先过滤密码、密钥、token 等敏感字段，
// 再对过长内容做有界截断，避免敏感信息泄漏或单条记录过大撑爆存储。
package audit

import (
	"encoding/json"
	"sort"
	"strings"
)

const (
	// maxParamsBytes 限制单条 params_json 的最终 JSON 字节数。
	maxParamsBytes = 4096
	// maxStringRunes 限制单个字符串值的字符数，避免长文案/日志刷屏。
	maxStringRunes = 512
	// maxSliceItems 限制数组保留条数。
	maxSliceItems = 50
	// maxMapEntries 限制对象保留字段数。
	maxMapEntries = 50
	// maxNestDepth 限制递归脱敏深度，防止异常嵌套导致栈或 CPU 消耗。
	maxNestDepth = 6
)

// sensitiveKeyParts 是参数键名中命中即脱敏的关键词（小写匹配）。
var sensitiveKeyParts = []string{
	"password", "passwd", "token", "secret", "signature", "authorization", "cookie", "dsn",
}

// SanitizeParams 对原始 JSON 参数做敏感字段脱敏与长度截断。
//
// 非 JSON 原文不直接回写，避免未解析文本中混入密钥后原样落库；统一替换为标记结构。
func SanitizeParams(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "{}"
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return `{"_invalid":true}`
	}
	value = sanitizeValue(value, 0)
	out, err := json.Marshal(value)
	if err != nil || len(out) > maxParamsBytes {
		return `{"_truncated":true}`
	}
	return string(out)
}

// sanitizeValue 递归处理 JSON 基本类型，对敏感键与超长内容做替换/截断。
func sanitizeValue(value any, depth int) any {
	if depth > maxNestDepth {
		return "[truncated]"
	}
	switch v := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(v)+1)
		for i, k := range keys {
			if i >= maxMapEntries {
				out["_truncated_keys"] = true
				break
			}
			if isSensitiveKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = sanitizeValue(v[k], depth+1)
		}
		return out
	case []any:
		n := len(v)
		truncated := false
		if n > maxSliceItems {
			n = maxSliceItems
			truncated = true
		}
		out := make([]any, 0, n+1)
		for i := 0; i < n; i++ {
			out = append(out, sanitizeValue(v[i], depth+1))
		}
		if truncated {
			out = append(out, "[truncated]")
		}
		return out
	case string:
		return truncateRunes(v, maxStringRunes)
	default:
		return value
	}
}

// isSensitiveKey 判断字段名是否包含敏感关键词。
func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, part := range sensitiveKeyParts {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// truncateRunes 按字符数截断字符串，避免截断多字节 UTF-8 字符产生乱码。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// Truncate 按字符数截断普通字段（动作、错误信息、IP、请求 ID 等），超出时追加省略号。
func Truncate(s string, max int) string {
	return truncateRunes(s, max)
}
