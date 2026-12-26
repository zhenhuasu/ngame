package app

import (
	"os"
	"path/filepath"
	"testing"
)

// TestBootInvalidConfig 验证配置文件不存在或非法时 Boot 返回错误而非 panic。
func TestBootInvalidConfig(t *testing.T) {
	if _, err := Boot(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("Boot should fail when config file does not exist")
	}

	badPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badPath, []byte(":\n  - ["), 0o644); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := Boot(badPath); err == nil {
		t.Fatal("Boot should fail on invalid yaml")
	}
}

// TestBootAndClose 验证 Boot 初始化公共资源且 Close 可取消根上下文、支持重复调用。
func TestBootAndClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svc.yaml")
	content := `service: test-svc
metrics:
  addr: ""
log:
  development: true
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	rt, err := Boot(path)
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if rt.Cfg == nil || rt.Logger == nil || rt.Ctx == nil || rt.Cancel == nil {
		t.Fatalf("Boot returned incomplete runtime: %+v", rt)
	}
	if err := rt.Ctx.Err(); err != nil {
		t.Fatalf("runtime ctx canceled before Close: %v", err)
	}
	rt.Close()
	if err := rt.Ctx.Err(); err == nil {
		t.Fatal("Close should cancel runtime context")
	}
	// 退出路径可能由业务显式 Cancel 后 defer Close，重复关闭必须安全。
	rt.Close()
	var nilRuntime *Runtime
	nilRuntime.Close()
}
