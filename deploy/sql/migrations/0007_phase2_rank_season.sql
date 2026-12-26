-- 阶段二（批次 4：排行榜赛季与多维榜）存量库迁移。
-- 说明：rank_season / rank_season_reward / rank_season_snapshot 均位于 global keyspace。
-- 赛季结算发奖记录与快照通过唯一键保证重复执行幂等；大表变更建议低峰期执行。

CREATE TABLE IF NOT EXISTS rank_season (
    season_id         BIGINT       NOT NULL,
    name              VARCHAR(128) NOT NULL DEFAULT '',
    start_at          BIGINT       NOT NULL DEFAULT 0,
    end_at            BIGINT       NOT NULL DEFAULT 0,
    stage_min         INT          NOT NULL DEFAULT 0,
    stage_max         INT          NOT NULL DEFAULT 0,
    modes             VARCHAR(128) NOT NULL DEFAULT '',
    reward_rules_json TEXT         NULL,
    top_n             INT          NOT NULL DEFAULT 100,
    status            VARCHAR(16)  NOT NULL DEFAULT 'active',
    settled_at        BIGINT       NOT NULL DEFAULT 0,
    created_at        DATETIME(3)  NULL,
    updated_at        DATETIME(3)  NULL,
    PRIMARY KEY (season_id),
    KEY idx_rank_season_start_at (start_at),
    KEY idx_rank_season_end_at (end_at),
    KEY idx_rank_season_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS rank_season_reward (
    id          BIGINT       NOT NULL AUTO_INCREMENT,
    season_id   BIGINT       NOT NULL,
    player_id   BIGINT       NOT NULL,
    board_rank  INT          NOT NULL DEFAULT 0,
    biz_id      VARCHAR(128) NOT NULL,
    reward_json TEXT         NULL,
    status      VARCHAR(16)  NOT NULL DEFAULT 'pending',
    retry_count INT          NOT NULL DEFAULT 0,
    last_error  VARCHAR(255) NOT NULL DEFAULT '',
    created_at  DATETIME(3)  NULL,
    updated_at  DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_rank_season_reward_player (season_id, player_id),
    UNIQUE KEY idx_rank_season_reward_biz (biz_id),
    KEY idx_rank_season_reward_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS rank_season_snapshot (
    id         BIGINT      NOT NULL AUTO_INCREMENT,
    season_id  BIGINT      NOT NULL,
    board      VARCHAR(16) NOT NULL DEFAULT '',
    board_key  VARCHAR(64) NOT NULL DEFAULT '',
    board_rank INT         NOT NULL DEFAULT 0,
    player_id  BIGINT      NOT NULL,
    score      INT         NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_rank_season_snapshot (season_id, board, board_key, board_rank)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
