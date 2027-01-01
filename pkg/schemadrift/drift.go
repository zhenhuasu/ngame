// Package schemadrift 提供 schema 单一真源的漂移检查工具。
//
// 线上 schema 的唯一真源是 deploy/sql/schema/*.sql（由 deploy/sql/migrations 增量迁移维护），
// 本包静态解析 SQL DDL 与 Go GORM model 定义并做双向列比对：
//   - 权威模型（非 *Read 结构）必须与 schema 表列集合完全一致；
//   - 只读投影模型（*Read 结构，用于 admin 跨库查询）的列必须是 schema 列的子集。
//
// 检查放在单测中由 CI 执行，人为修改 model 或 schema 任一侧都会报错。
package schemadrift

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// modelTable 描述一个 GORM 模型对应的表与列。
type modelTable struct {
	Table   string
	Columns map[string]struct{}
	Read    bool
}

// Check 检查仓库根目录下 deploy/sql/schema 与 model 定义的列一致性，返回可读的不一致列表。
func Check(root string) ([]string, error) {
	schema, err := parseSchemaDir(filepath.Join(root, "deploy", "sql", "schema"))
	if err != nil {
		return nil, err
	}
	models, readModels, err := parseModels(root)
	if err != nil {
		return nil, err
	}

	var issues []string
	// 权威模型与 schema：表必须存在且列集合完全一致（双向检查缺失与多余列）。
	for table, cols := range models {
		schemaCols, ok := schema[table]
		if !ok {
			issues = append(issues, fmt.Sprintf("model table %q missing from deploy/sql/schema/*.sql", table))
			continue
		}
		for col := range cols {
			if _, ok := schemaCols[col]; !ok {
				issues = append(issues, fmt.Sprintf("model column %s.%s missing from schema SQL", table, col))
			}
		}
		for col := range schemaCols {
			if _, ok := cols[col]; !ok {
				issues = append(issues, fmt.Sprintf("schema column %s.%s not declared by model", table, col))
			}
		}
	}
	// 只读投影：表必须存在；列允许来自联查的其他表（如 admin MailRead 联查 mail/player_mail），
	// 因此校验列必须至少存在于 schema 的某张表中，仍可发现拼写错误或未迁移的新列。
	allColumns := make(map[string]struct{})
	for _, cols := range schema {
		for col := range cols {
			allColumns[col] = struct{}{}
		}
	}
	for table, cols := range readModels {
		schemaCols, ok := schema[table]
		if !ok {
			issues = append(issues, fmt.Sprintf("read model table %q missing from schema SQL", table))
			continue
		}
		for col := range cols {
			if _, ok := schemaCols[col]; ok {
				continue
			}
			if _, ok := allColumns[col]; !ok {
				issues = append(issues, fmt.Sprintf("read model column %s.%s missing from schema SQL", table, col))
			}
		}
	}
	sort.Strings(issues)
	return issues, nil
}

// parseSchemaDir 解析目录下全部 .sql 文件的 CREATE TABLE 列集合。
func parseSchemaDir(dir string) (map[string]map[string]struct{}, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read schema dir: %w", err)
	}
	out := make(map[string]map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read schema %s: %w", entry.Name(), err)
		}
		parseSchemaSQL(string(raw), out)
	}
	return out, nil
}

var createTableRe = regexp.MustCompile(`(?i)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + "`?" + `([A-Za-z0-9_]+)` + "`?" + `\s*\(`)

// parseSchemaSQL 解析 DDL 文本中的 CREATE TABLE 语句并合并入 out。
func parseSchemaSQL(sqlText string, out map[string]map[string]struct{}) {
	var current string
	for _, line := range strings.Split(sqlText, "\n") {
		trimmed := strings.TrimSpace(line)
		if current == "" {
			if m := createTableRe.FindStringSubmatch(line); m != nil {
				current = m[1]
				if out[current] == nil {
					out[current] = make(map[string]struct{})
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, ")") {
			current = ""
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		// 跳过表级约束/索引行。
		upper := strings.ToUpper(trimmed)
		skip := false
		for _, prefix := range []string{"PRIMARY ", "PRIMARY(", "KEY ", "UNIQUE ", "INDEX ", "CONSTRAINT ", "FULLTEXT ", "FOREIGN ", "CHECK "} {
			if strings.HasPrefix(upper, prefix) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		col := strings.Trim(trimmed, "`")
		if idx := strings.IndexAny(col, " \t"); idx > 0 {
			col = strings.Trim(col[:idx], "`")
		}
		if col != "" {
			out[current][col] = struct{}{}
		}
	}
}

// parseModels 扫描仓库 Go 源码，返回权威模型与只读投影模型的表列集合。
func parseModels(root string) (map[string]map[string]struct{}, map[string]map[string]struct{}, error) {
	authoritative := make(map[string]map[string]struct{})
	reads := make(map[string]map[string]struct{})
	// 每个目录收集一次：先解析全部文件建立 struct -> TableName 映射与结构体字段。
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		base := d.Name()
		// 跳过测试无关大目录与隐藏目录，降低扫描成本。
		if path != root && (base == ".git" || base == "node_modules" || base == "vendor" || strings.HasPrefix(base, ".")) {
			return filepath.SkipDir
		}
		if !dirMayContainModels(root, path) {
			return nil
		}
		return parseModelDir(path, authoritative, reads)
	})
	if err != nil {
		return nil, nil, err
	}
	return authoritative, reads, nil
}

// dirMayContainModels 只扫描 internal/*/model 与 pkg/outbox（当前存放 GORM 模型的目录）。
func dirMayContainModels(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	if rel == "pkg/outbox" {
		return true
	}
	parts := strings.Split(rel, "/")
	return len(parts) == 3 && parts[0] == "internal" && parts[2] == "model"
}

// parseModelDir 解析一个模型目录内所有非测试 Go 文件的表名映射与字段列。
func parseModelDir(dir string, authoritative, reads map[string]map[string]struct{}) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	type parsedFile struct {
		file *ast.File
	}
	var files []parsedFile
	tableNames := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", entry.Name(), err)
		}
		files = append(files, parsedFile{file: f})
		// 收集 func (X) TableName() string { return "table" }。
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "TableName" || fn.Recv == nil || len(fn.Recv.List) == 0 {
				continue
			}
			recv := receiverTypeName(fn.Recv.List[0].Type)
			if recv == "" {
				continue
			}
			for _, stmt := range fn.Body.List {
				ret, ok := stmt.(*ast.ReturnStmt)
				if !ok || len(ret.Results) != 1 {
					continue
				}
				lit, ok := ret.Results[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if name, err := strconv.Unquote(lit.Value); err == nil {
					tableNames[recv] = name
				}
			}
		}
	}
	for _, pf := range files {
		for _, decl := range pf.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				table, ok := tableNames[ts.Name.Name]
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				target := authoritative
				if strings.HasSuffix(ts.Name.Name, "Read") {
					target = reads
				}
				cols := target[table]
				if cols == nil {
					cols = make(map[string]struct{})
					target[table] = cols
				}
				for _, field := range st.Fields.List {
					if len(field.Names) == 0 {
						continue // 嵌入字段当前模型未使用
					}
					col, skip := gormColumn(field)
					if skip {
						continue
					}
					for _, name := range field.Names {
						c := col
						if c == "" {
							c = snakeCase(name.Name)
						}
						cols[c] = struct{}{}
					}
				}
			}
		}
	}
	return nil
}

// receiverTypeName 从方法接收者表达式提取类型名（兼容 *T 与 T）。
func receiverTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverTypeName(t.X)
	case *ast.Ident:
		return t.Name
	default:
		return ""
	}
}

// gormColumn 解析字段 gorm tag 的 column 名；gorm:"-" 返回 skip。
func gormColumn(field *ast.Field) (string, bool) {
	if field.Tag == nil {
		return "", false
	}
	raw, err := strconv.Unquote(field.Tag.Value)
	if err != nil {
		return "", false
	}
	tag, ok := parseStructTag(raw)["gorm"]
	if !ok {
		return "", false
	}
	if tag == "-" {
		return "", true
	}
	for _, part := range strings.Split(tag, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "column:") {
			return strings.TrimPrefix(part, "column:"), false
		}
	}
	return "", false
}

// parseStructTag 解析反引号结构体 tag 为 key:value 映射。
func parseStructTag(raw string) map[string]string {
	out := make(map[string]string)
	for raw != "" {
		raw = strings.TrimLeft(raw, " ")
		if raw == "" {
			break
		}
		i := strings.Index(raw, ":")
		if i < 0 {
			break
		}
		key := raw[:i]
		raw = raw[i+1:]
		if raw == "" || raw[0] != '"' {
			break
		}
		end := 1
		for end < len(raw) {
			if raw[end] == '\\' {
				end += 2
				continue
			}
			if raw[end] == '"' {
				break
			}
			end++
		}
		if end >= len(raw) {
			break
		}
		val, err := strconv.Unquote(raw[:end+1])
		raw = raw[end+1:]
		if err == nil {
			out[key] = val
		}
	}
	return out
}

// snakeCase 复刻 GORM 默认命名策略（ID/缩写边界转下划线小写）。
func snakeCase(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
