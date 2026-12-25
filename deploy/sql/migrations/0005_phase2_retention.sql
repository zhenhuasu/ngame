-- 阶段二（批次 2：签到 / 任务 / 成就 / 新手引导）存量库迁移。
-- 说明：global keyspace 与 player_sharded keyspace 需分别在对应目标库/keyspace 执行。

-- 阶段二（批次 2：签到 / 任务 / 成就 / 新手引导）配置表（global keyspace）
CREATE TABLE IF NOT EXISTS signin_config (
    id                  INT          NOT NULL,
    cycle_days          INT          NOT NULL DEFAULT 7,
    daily_rewards_json  TEXT         NULL,
    streak_rewards_json TEXT         NULL,
    timezone            VARCHAR(64)  NOT NULL DEFAULT 'Asia/Shanghai',
    enabled             TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at          DATETIME(3)  NULL,
    PRIMARY KEY (id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS quest_config (
    quest_id     INT          NOT NULL,
    name         VARCHAR(128) NOT NULL DEFAULT '',
    description  VARCHAR(255) NOT NULL DEFAULT '',
    type         VARCHAR(32)  NOT NULL DEFAULT '',
    target       INT          NOT NULL DEFAULT 1,
    period       VARCHAR(16)  NOT NULL DEFAULT 'daily',
    reward_json  TEXT         NULL,
    jump         VARCHAR(128) NOT NULL DEFAULT '',
    sort_order   INT          NOT NULL DEFAULT 0,
    enabled      TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at   DATETIME(3)  NULL,
    PRIMARY KEY (quest_id),
    KEY idx_quest_config_order (sort_order)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS achievement_config (
    achievement_id INT          NOT NULL,
    name           VARCHAR(128) NOT NULL DEFAULT '',
    description    VARCHAR(255) NOT NULL DEFAULT '',
    type           VARCHAR(32)  NOT NULL DEFAULT '',
    target         INT          NOT NULL DEFAULT 1,
    reward_json    TEXT         NULL,
    jump           VARCHAR(128) NOT NULL DEFAULT '',
    sort_order     INT          NOT NULL DEFAULT 0,
    enabled        TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at     DATETIME(3)  NULL,
    PRIMARY KEY (achievement_id),
    KEY idx_achievement_order (sort_order)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS guide_config (
    step        INT          NOT NULL,
    title       VARCHAR(128) NOT NULL DEFAULT '',
    description VARCHAR(255) NOT NULL DEFAULT '',
    reward_json TEXT         NULL,
    enabled     TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at  DATETIME(3)  NULL,
    PRIMARY KEY (step)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段二（批次 2：签到 / 任务 / 成就 / 新手引导）玩家留存表（player_sharded keyspace）
CREATE TABLE IF NOT EXISTS player_signin (
    player_id BIGINT      NOT NULL,
    sign_date VARCHAR(8)  NOT NULL,
    streak    INT         NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, sign_date)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_quest_progress (
    player_id  BIGINT      NOT NULL,
    quest_id   INT         NOT NULL,
    period_key VARCHAR(32) NOT NULL,
    progress   INT         NOT NULL DEFAULT 0,
    claimed    TINYINT(1)  NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, quest_id, period_key),
    KEY idx_quest_progress_player (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_guide (
    player_id  BIGINT      NOT NULL,
    step       INT         NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_event_ledger (
    player_id  BIGINT       NOT NULL,
    event_id   VARCHAR(128) NOT NULL,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (player_id, event_id),
    KEY idx_player_event_created (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
