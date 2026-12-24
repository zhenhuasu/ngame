package reconcile

import (
	"context"
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestNewDefaults 验证 Runner 在未配置批次时的默认值，并保证 globalDB 回退到 db。
func TestNewDefaults(t *testing.T) {
	r := New(nil, nil, nil, 0, 0)
	if r.batchSize != 500 || r.sampleLimit != 20 {
		t.Fatalf("unexpected defaults: batch=%d sample=%d", r.batchSize, r.sampleLimit)
	}
	if r.globalDB != r.db {
		t.Fatal("globalDB should fallback to db")
	}
}

// TestCheckDiamondBalance 验证钻石账户余额与最新流水 balance_after 不一致时能被对账发现。
func TestCheckDiamondBalance(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rec.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, q := range []string{
		`CREATE TABLE diamond_account (player_id INTEGER PRIMARY KEY, balance INTEGER, updated_at DATETIME)`,
		`CREATE TABLE diamond_ledger (id INTEGER PRIMARY KEY AUTOINCREMENT, player_id INTEGER, biz_type TEXT, biz_id TEXT, amount INTEGER, balance_after INTEGER, created_at DATETIME)`,
	} {
		if err := db.Exec(q).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	// player 1 一致；player 2 账户余额与最新流水不一致；player 3 仅历史流水不同但最新一致
	if err := db.Exec(`INSERT INTO diamond_account (player_id, balance) VALUES (1, 100), (2, 90), (3, 50)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO diamond_ledger (player_id, biz_type, biz_id, amount, balance_after) VALUES
		(1, 'a', '1', 100, 100),
		(2, 'a', '1', 100, 100),
		(2, 'b', '2', -10, 90),
		(3, 'a', '1', 50, 50),
		(3, 'b', '2', 10, 60),
		(3, 'c', '3', -10, 50)`).Error; err != nil {
		t.Fatal(err)
	}
	// 修正 player 2 场景：账户 90 与最新 90 一致，改为制造真实差异
	if err := db.Exec(`UPDATE diamond_account SET balance = 95 WHERE player_id = 2`).Error; err != nil {
		t.Fatal(err)
	}
	r := New(db, nil, nil, 0, 0)
	res, err := r.checkDiamondBalance(context.Background())
	if err != nil {
		t.Fatalf("check diamond balance: %v", err)
	}
	if res.Count != 1 || len(res.Samples) != 1 || res.Samples[0].PlayerID != 2 || res.Samples[0].Check != CheckDiamondBalance {
		t.Fatalf("unexpected diamond reconcile result: %+v", res)
	}
}
