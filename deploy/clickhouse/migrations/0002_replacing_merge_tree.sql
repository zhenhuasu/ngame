-- 已有环境升级：把 MergeTree 重建为 ReplacingMergeTree(created_at)，减少消息重放产生的重复分析行。
-- ClickHouse 不能直接 ALTER 表引擎，使用新表回填 + EXCHANGE TABLES 原子切换。
-- 执行前请确认磁盘空间足够容纳一份副本，并在低峰期操作。

CREATE TABLE IF NOT EXISTS ngame.battle_record_v2
(
    id           Int64,
    battle_id    String,
    player_id    Int64,
    stage_id     Int32,
    seed         UInt64,
    actions_json String CODEC(ZSTD(3)),
    result_json  String CODEC(ZSTD(3)),
    verified     UInt8,
    verify_mode  LowCardinality(String),
    created_at   DateTime
)
ENGINE = ReplacingMergeTree(created_at)
PARTITION BY toYYYYMMDD(created_at)
ORDER BY (player_id, created_at, id)
TTL toDateTime(created_at) + INTERVAL 180 DAY DELETE
SETTINGS index_granularity = 8192;

INSERT INTO ngame.battle_record_v2
SELECT id, battle_id, player_id, stage_id, seed, actions_json, result_json, verified, verify_mode, created_at
FROM ngame.battle_record;

EXCHANGE TABLES ngame.battle_record AND ngame.battle_record_v2;
DROP TABLE ngame.battle_record_v2;

CREATE TABLE IF NOT EXISTS ngame.risk_event_v2
(
    id         Int64,
    event_type LowCardinality(String),
    player_id  Int64,
    battle_id  String,
    severity   LowCardinality(String),
    detail     String CODEC(ZSTD(3)),
    created_at DateTime
)
ENGINE = ReplacingMergeTree(created_at)
PARTITION BY toYYYYMMDD(created_at)
ORDER BY (event_type, created_at, id)
TTL toDateTime(created_at) + INTERVAL 180 DAY DELETE
SETTINGS index_granularity = 8192;

INSERT INTO ngame.risk_event_v2
SELECT id, event_type, player_id, battle_id, severity, detail, created_at
FROM ngame.risk_event;

EXCHANGE TABLES ngame.risk_event AND ngame.risk_event_v2;
DROP TABLE ngame.risk_event_v2;
