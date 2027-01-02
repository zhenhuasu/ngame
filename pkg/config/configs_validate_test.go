package config

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// repoRootFromConfigTest 返回仓库根目录（go test 的包工作目录为 pkg/config）。
func repoRootFromConfigTest(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %s missing go.mod: %v", root, err)
	}
	return root
}

// TestYAMLAndJSONConfigsValid 校验 configs/ 与 deploy/ 下全部 YAML/JSON 文件语法有效。
//
// 覆盖所有服务配置、K8s 清单、docker-compose、监控配置与 Vitess vschema，
// 避免 CI 中手写配置出现缩进/重复键/非法 JSON 后才在部署阶段暴露。
func TestYAMLAndJSONConfigsValid(t *testing.T) {
	root := repoRootFromConfigTest(t)
	var files []string
	for _, dir := range []string{"configs", "deploy"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if ext == ".yaml" || ext == ".yml" || ext == ".json" {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(files) == 0 {
		t.Fatal("no yaml/json config files found under configs/ or deploy/")
	}
	for _, path := range files {
		path := path
		t.Run(strings.TrimPrefix(path, root+string(filepath.Separator)), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if strings.EqualFold(filepath.Ext(path), ".json") {
				if !json.Valid(data) {
					t.Fatalf("invalid JSON in %s", path)
				}
				return
			}
			dec := yaml.NewDecoder(strings.NewReader(string(data)))
			for {
				var doc any
				err := dec.Decode(&doc)
				if err == io.EOF {
					return
				}
				if err != nil {
					t.Fatalf("invalid YAML in %s: %v", path, err)
				}
			}
		})
	}
}
