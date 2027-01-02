package repo

import (
	"context"
	"testing"
	"time"

	"ngame/internal/arena/model"
	"ngame/internal/testkit"
)

// newRankingRepo 创建带 arena 全部表的 SQLite 仓储，并预置多赛季排行数据用于验证排序与计数语义。
//
// 数据设计覆盖：同分按 player_id 升序、跨赛季隔离、以及给定玩家恰好等于/高于最高分等边界。
func newRankingRepo(t testing.TB) (*Repository, context.Context) {
	t.Helper()
	db := testkit.OpenSQLite(t, "arena_ranking.db")
	r := New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	now := time.Unix(1700000000, 0)
	rows := []model.PlayerRating{
		{SeasonID: 1, PlayerID: 1001, Rating: 100, UpdatedAt: now},
		{SeasonID: 1, PlayerID: 1002, Rating: 100, UpdatedAt: now},
		{SeasonID: 1, PlayerID: 1003, Rating: 90, UpdatedAt: now},
		{SeasonID: 1, PlayerID: 1004, Rating: 120, UpdatedAt: now},
		// 赛季 2 的干扰数据：查询赛季 1 时不得出现。
		{SeasonID: 2, PlayerID: 2001, Rating: 999, UpdatedAt: now},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed ratings: %v", err)
	}
	return r, context.Background()
}

// TestListRatingsOrder 验证榜单按 rating DESC, player_id ASC 稳定排序，并遵守 limit 与赛季隔离。
func TestListRatingsOrder(t *testing.T) {
	r, ctx := newRankingRepo(t)

	got, err := r.ListRatings(ctx, 1, 10)
	if err != nil {
		t.Fatalf("list ratings: %v", err)
	}
	wantIDs := []int64{1004, 1001, 1002, 1003}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d rows want %d: %+v", len(got), len(wantIDs), got)
	}
	for i, id := range wantIDs {
		if got[i].PlayerID != id {
			t.Fatalf("row %d player_id=%d want %d (full=%+v)", i, got[i].PlayerID, id, got)
		}
	}
	if got[0].Rating != 120 || got[1].Rating != 100 {
		t.Fatalf("unexpected ratings: %+v", got)
	}

	limited, err := r.ListRatings(ctx, 1, 2)
	if err != nil {
		t.Fatalf("list ratings limited: %v", err)
	}
	if len(limited) != 2 || limited[0].PlayerID != 1004 || limited[1].PlayerID != 1001 {
		t.Fatalf("limit 2 order unexpected: %+v", limited)
	}

	// limit<=0 与 >200 回退默认 100，不因非法值返回空结果。
	for _, limit := range []int{0, -1, 500} {
		rows, err := r.ListRatings(ctx, 1, limit)
		if err != nil {
			t.Fatalf("list ratings limit=%d: %v", limit, err)
		}
		if len(rows) != len(wantIDs) {
			t.Fatalf("limit=%d got %d rows want %d", limit, len(rows), len(wantIDs))
		}
	}
}

// TestCountHigherRating 验证排名计数与榜单顺序完全一致（同分按更小 player_id 在前）。
func TestCountHigherRating(t *testing.T) {
	r, ctx := newRankingRepo(t)

	cases := []struct {
		name     string
		seasonID int64
		playerID int64
		rating   int32
		want     int64
	}{
		{name: "top player has no one ahead", seasonID: 1, playerID: 1004, rating: 120, want: 0},
		{name: "same rating smaller id counts as ahead", seasonID: 1, playerID: 1002, rating: 100, want: 2},
		{name: "same rating smallest id", seasonID: 1, playerID: 1001, rating: 100, want: 1},
		{name: "only lower ratings behind", seasonID: 1, playerID: 1003, rating: 90, want: 3},
		{name: "other season isolated", seasonID: 2, playerID: 2001, rating: 999, want: 0},
		{name: "missing player counts higher and tied ahead", seasonID: 1, playerID: 9999, rating: 100, want: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.CountHigherRating(ctx, tc.seasonID, tc.playerID, tc.rating)
			if err != nil {
				t.Fatalf("count higher: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CountHigherRating(%d,%d,%d)=%d want %d", tc.seasonID, tc.playerID, tc.rating, got, tc.want)
			}
		})
	}
}

// seedBenchmarkRatings 批量插入 1000 名玩家跨 2 个赛季的排行数据，作为查询基准的固定数据集。
func seedBenchmarkRatings(b *testing.B, r *Repository) {
	b.Helper()
	now := time.Unix(1700000000, 0)
	rows := make([]model.PlayerRating, 0, 2000)
	for season := int64(1); season <= 2; season++ {
		for i := 0; i < 1000; i++ {
			rows = append(rows, model.PlayerRating{
				SeasonID:  season,
				PlayerID:  100000 + season*10000 + int64(i),
				Rating:    int32(1000 + i*3%2000),
				UpdatedAt: now,
			})
		}
	}
	if err := r.DB().CreateInBatches(&rows, 200).Error; err != nil {
		b.Fatalf("seed benchmark ratings: %v", err)
	}
}

// newBenchmarkRanks 构建基准测试仓储（SQLite 仅作为查询 SQL/调用开销基线，索引效果见迁移说明）。
func newBenchmarkRanks(b *testing.B) (*Repository, context.Context) {
	b.Helper()
	db := testkit.OpenSQLite(b, "arena_rank_bench.db")
	r := New(db)
	if err := r.AutoMigrate(); err != nil {
		b.Fatalf("auto migrate: %v", err)
	}
	seedBenchmarkRatings(b, r)
	return r, context.Background()
}

// BenchmarkListRatings 测量榜单 Top100 查询路径开销。
func BenchmarkListRatings(b *testing.B) {
	r, ctx := newBenchmarkRanks(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, err := r.ListRatings(ctx, 1, 100)
		if err != nil {
			b.Fatalf("list ratings: %v", err)
		}
		if len(rows) != 100 {
			b.Fatalf("unexpected rows: %d", len(rows))
		}
	}
}

// BenchmarkCountHigherRating 测量自身排名计数路径开销（拆分后的两个范围计数）。
func BenchmarkCountHigherRating(b *testing.B) {
	r, ctx := newBenchmarkRanks(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := r.CountHigherRating(ctx, 1, 100500, 1500)
		if err != nil {
			b.Fatalf("count higher: %v", err)
		}
		if got < 0 {
			b.Fatalf("invalid count: %d", got)
		}
	}
}

// TestRankingExactTieBreak 用更大批量验证同分玩家顺序与 CountHigherRating 的逐名一致性。
func TestRankingExactTieBreak(t *testing.T) {
	db := testkit.OpenSQLite(t, "arena_tie.db")
	r := New(db)
	if err := r.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	now := time.Unix(1700000000, 0)
	rows := make([]model.PlayerRating, 0, 50)
	for i := 0; i < 50; i++ {
		rows = append(rows, model.PlayerRating{
			SeasonID:  7,
			PlayerID:  int64(500 - i*3), // 递减，验证同分时仍按 player_id 升序
			Rating:    1500,
			UpdatedAt: now,
		})
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed tie ratings: %v", err)
	}
	list, err := r.ListRatings(context.Background(), 7, 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 50 {
		t.Fatalf("got %d rows", len(list))
	}
	for i, row := range list {
		if i > 0 && list[i-1].PlayerID > row.PlayerID {
			t.Fatalf("tie order broken at %d: %d > %d", i, list[i-1].PlayerID, row.PlayerID)
		}
		got, err := r.CountHigherRating(context.Background(), 7, row.PlayerID, row.Rating)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		if got != int64(i) {
			t.Fatalf("rank mismatch for %d at index %d: got %d", row.PlayerID, i, got)
		}
	}
}
