-- ClickHouse 分析库初始化：战斗记录与风控事件。
-- 数据来自 Kafka/NATS 事件流（battle.recorded / risk.event），允许最终一致；
-- 查询/风控权威表仍保留在 MySQL，ClickHouse 用于海量留痕分析。
CREATE DATABASE IF NOT EXISTS ngame;

CREATE TABLE IF NOT EXISTS ngame.battle_record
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
ENGINE = MergeTree
PARTITION BY toYYYYMMDD(created_at)
ORDER BY (player_id, created_at, id)
TTL toDateTime(created_at) + INTERVAL 180 DAY DELETE
SETTINGS index_granularity = 8192;

CREATE TABLE IF NOT EXISTS ngame.risk_event
(
    id         Int64,
    event_type LowCardinality(String),
    player_id  Int64,
    battle_id  String,
    severity   LowCardinality(String),
    detail     String CODEC(ZSTD(3)),
    created_at DateTime
)
ENGINE = MergeTree
PARTITION BY toYYYYMMDD(created_at)
ORDER BY (event_type, created_at, id)
TTL toDateTime(created_at) + INTERVAL 180 DAY DELETE
SETTINGS index_granularity = 8192;
