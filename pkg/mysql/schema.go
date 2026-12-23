package mysql

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"gorm.io/gorm"
)

// identPattern 限制动态拼接的表名/索引名，仅允许字母、数字、下划线。
var identPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// EnsureIndex 确保 table 上 index 的列定义与 columns 完全一致。
//
// GORM AutoMigrate 只按索引名判断是否存在，不会修正同名但列不同的旧索引；
// 本地已有数据卷从旧 schema 升级时（例如 mail 唯一键从 biz_id 改为
// (player_id, biz_id)），需要通过本函数删除旧定义并按 createSQL 重建。
// 生产环境关闭 auto_migrate，由 deploy/sql/migrations 统一迁移。
func EnsureIndex(db *gorm.DB, table, index string, columns []string, createSQL string) error {
	if !identPattern.MatchString(table) || !identPattern.MatchString(index) || len(columns) == 0 {
		return fmt.Errorf("invalid index definition %s.%s", table, index)
	}
	for _, col := range columns {
		if !identPattern.MatchString(col) {
			return fmt.Errorf("invalid index column %q", col)
		}
	}
	existing, ok, err := indexColumns(db, table, index)
	if err != nil {
		return err
	}
	expect := strings.Join(columns, ",")
	if ok && existing == expect {
		return nil
	}
	if ok {
		if err := db.Exec(fmt.Sprintf("DROP INDEX `%s` ON `%s`", index, table)).Error; err != nil {
			return fmt.Errorf("drop old index %s.%s: %w", table, index, err)
		}
	}
	if err := db.Exec(createSQL).Error; err != nil {
		return fmt.Errorf("create index %s.%s: %w", table, index, err)
	}
	return nil
}

// DropIndexIfExists 在索引存在时删除它，用于清理已废弃的旧唯一约束。
func DropIndexIfExists(db *gorm.DB, table, index string) error {
	if !identPattern.MatchString(table) || !identPattern.MatchString(index) {
		return fmt.Errorf("invalid index identifier %s.%s", table, index)
	}
	_, ok, err := indexColumns(db, table, index)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return db.Exec(fmt.Sprintf("DROP INDEX `%s` ON `%s`", index, table)).Error
}

// indexColumns 返回指定索引按 seq_in_index 排列的列名，用于判断索引是否需要重建。
// information_schema.statistics 对不存在的索引不返回行，GROUP_CONCAT 结果为 NULL。
func indexColumns(db *gorm.DB, table, index string) (string, bool, error) {
	var cols sql.NullString
	err := db.Raw(
		`SELECT GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX) AS cols
		   FROM information_schema.STATISTICS
		  WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`,
		table, index,
	).Scan(&cols).Error
	if err != nil {
		return "", false, err
	}
	if !cols.Valid {
		return "", false, nil
	}
	return cols.String, true, nil
}
