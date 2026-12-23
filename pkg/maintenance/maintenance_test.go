package maintenance

import (
	"testing"
	"time"
)

// TestDeleteBeforeRejectsInvalidIdentifier 验证表名/列名白名单校验，防止 SQL 拼接注入。
func TestDeleteBeforeRejectsInvalidIdentifier(t *testing.T) {
	cases := []Task{
		{Table: "battle_record; DROP TABLE player", TimeColumn: "created_at"},
		{Table: "battle_record", TimeColumn: "created_at) --"},
	}
	for _, task := range cases {
		if _, err := DeleteBefore(t.Context(), nil, task, time.Now()); err == nil {
			t.Fatalf("expected invalid identifier error for %+v", task)
		}
	}
}
