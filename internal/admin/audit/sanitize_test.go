package audit

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSanitizeParamsRedactsSensitiveKeys 验证密码、token、签名、DSN 等敏感字段在任意层级都被替换，
// 非敏感字段保留，非法 JSON 不原样落库。
func TestSanitizeParamsRedactsSensitiveKeys(t *testing.T) {
	if got := SanitizeParams("  "); got != "{}" {
		t.Fatalf("empty params got %q want {}", got)
	}
	if got := SanitizeParams("not-json password=abc"); got != `{"_invalid":true}` {
		t.Fatalf("invalid json got %q", got)
	}
	raw := `{
		"password": "p@ss",
		"access_token": "tok-1",
		"Authorization": "Bearer secret",
		"cookie": "sid=1",
		"mysql_dsn": "root:root@tcp(127.0.0.1)/ngame",
		"signature": "sig",
		"title": "补偿",
		"nested": {"secret": "s1", "client_secret": "s2", "ok": "keep"},
		"list": [{"token": "t2", "id": 7}]
	}`
	got := SanitizeParams(raw)
	for _, leaked := range []string{"p@ss", "tok-1", "Bearer secret", "sid=1", "root:root", `"sig"`, "s1", "s2", "t2"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("sanitized params leaked %q: %s", leaked, got)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("sanitized output invalid json: %v (%s)", err, got)
	}
	if parsed["title"] != "补偿" {
		t.Fatalf("title should be preserved: %v", parsed["title"])
	}
	nested := parsed["nested"].(map[string]any)
	if nested["ok"] != "keep" || nested["secret"] != "[REDACTED]" || nested["client_secret"] != "[REDACTED]" {
		t.Fatalf("nested redaction unexpected: %v", nested)
	}
	list := parsed["list"].([]any)
	if list[0].(map[string]any)["token"] != "[REDACTED]" {
		t.Fatalf("array element redaction unexpected: %v", list)
	}
}

// TestSanitizeParamsTruncatesOversizeInput 验证超长字符串、超长数组与超大 params 都会被有界截断，
// 避免单条审计记录撑爆 TEXT 列或拖慢查询。
func TestSanitizeParamsTruncatesOversizeInput(t *testing.T) {
	long := strings.Repeat("字", maxStringRunes+10)
	got := SanitizeParams(`{"content":"` + long + `"}`)
	if !strings.Contains(got, "...") || strings.Contains(got, strings.Repeat("字", maxStringRunes+1)) {
		t.Fatalf("long string not truncated: len=%d", len(got))
	}

	items := make([]string, maxSliceItems+5)
	for i := range items {
		items[i] = `"x"`
	}
	arrJSON := `{"items":[` + strings.Join(items, ",") + `]}`
	got = SanitizeParams(arrJSON)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("array truncated json invalid: %v", err)
	}
	if len(parsed["items"].([]any)) != maxSliceItems+1 {
		t.Fatalf("array length=%d want %d", len(parsed["items"].([]any)), maxSliceItems+1)
	}

	// 构造超过总字节上限但每个字段都未超单值上限的输入。
	big := make(map[string]any, 60)
	for i := 0; i < 60; i++ {
		big[string(rune('a'+i%26))+strings.Repeat("k", i)] = strings.Repeat("v", 300)
	}
	raw, err := json.Marshal(big)
	if err != nil {
		t.Fatalf("marshal big: %v", err)
	}
	if got := SanitizeParams(string(raw)); got != `{"_truncated":true}` {
		t.Fatalf("oversize params got %q want truncated marker", got)
	}
}

// TestTruncateRunes 验证按字符而非字节截断，避免中文被截成非法 UTF-8。
func TestTruncateRunes(t *testing.T) {
	if got := Truncate("管理员操作", 3); got != "管理员..." {
		t.Fatalf("truncate runes got %q", got)
	}
	if got := Truncate("ok", 5); got != "ok" {
		t.Fatalf("short string should unchanged, got %q", got)
	}
	if got := Truncate("abc", 0); got != "" {
		t.Fatalf("zero max got %q want empty", got)
	}
}
