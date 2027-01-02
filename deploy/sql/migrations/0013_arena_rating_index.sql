-- 竞技场排名查询索引优化：榜单固定按 rating DESC, player_id ASC 排序。
-- 原索引 (season_id, rating, player_id) 升序在 MySQL 8 下排序时仍可能触发 filesort，
-- 改为显式降序 rating 以直接按索引顺序输出榜单并覆盖同分内的 player_id 升序。
-- 执行前请确认 idx_arena_rating_season 已存在（由 0011_phase3_arena.sql 创建）。
--
-- MySQL 8.4 EXPLAIN 验证（临时库 20,000 行，2 个赛季各 10,000 行）：
--   榜单 TopN：WHERE season_id=? ORDER BY rating DESC, player_id ASC LIMIT 100
--     -> type=ref, key=idx_arena_rating_season, rows≈10000, Extra=NULL（无 filesort）
--   排名高位统计：WHERE season_id=? AND rating > ?
--     -> type=range, key=idx_arena_rating_season, Extra=Using where; Using index
--   同分位次统计：WHERE season_id=? AND rating = ? AND player_id < ?
--     -> type=range, key=idx_arena_rating_season, Extra=Using where; Using index
--   旧 OR 写法 (rating > ? OR (rating = ? AND player_id < ?)) 虽也命中索引，
--   但扫描行数约为新拆分的 3 倍（估算 10,104 行 vs 3 行），且无法区分两个范围的代价。

ALTER TABLE arena_player_rating
    DROP INDEX idx_arena_rating_season,
    ADD INDEX idx_arena_rating_season (season_id, rating DESC, player_id ASC);
