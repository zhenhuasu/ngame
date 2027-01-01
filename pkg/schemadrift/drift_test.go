package schemadrift

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSchemaMatchesModels 是 CI 的 schema drift 门禁：
// model 新增/删除字段必须同步 deploy/sql/schema/*.sql（并配套迁移脚本），否则测试失败。
func TestSchemaMatchesModels(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	issues, err := Check(root)
	if err != nil {
		t.Fatalf("schema drift check: %v", err)
	}
	if len(issues) > 0 {
		t.Fatalf("schema drift detected (%d issues):\n  %s", len(issues), joinIssues(issues))
	}
}

// TestCheckDetectsDrift 验证人为改动 model 或 schema 任一侧时 Check 能报出缺失/多余列。
func TestCheckDetectsDrift(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeFile("deploy/sql/schema/global.sql", `CREATE TABLE IF NOT EXISTS widget (
    id BIGINT NOT NULL,
    name VARCHAR(64) NOT NULL,
    legacy_col INT NOT NULL,
    PRIMARY KEY (id)
);`)
	writeFile("internal/demo/model/widget.go", `package model

type Widget struct {
	ID   int64  `+"`"+`gorm:"column:id;primaryKey"`+"`"+`
	Name string `+"`"+`gorm:"column:name"`+"`"+`
	NewCol int `+"`"+`gorm:"column:new_col"`+"`"+`
}

func (Widget) TableName() string { return "widget" }
`)
	issues, err := Check(root)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	joined := strings.Join(issues, "\n")
	if !strings.Contains(joined, "widget.new_col missing from schema SQL") {
		t.Fatalf("expected missing model column detected, got:\n%s", joined)
	}
	if !strings.Contains(joined, "widget.legacy_col not declared by model") {
		t.Fatalf("expected extra schema column detected, got:\n%s", joined)
	}
}

// joinIssues 将不一致项拼接成易读输出。
func joinIssues(issues []string) string {
	out := ""
	for _, issue := range issues {
		out += issue + "\n  "
	}
	return out
}
