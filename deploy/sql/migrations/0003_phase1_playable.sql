-- 阶段一存量库迁移（仅在已有旧表结构的 MySQL 上执行一次）。
-- 新库直接使用 deploy/sql/schema/global.sql 与 player_sharded.sql 即可。
-- 执行前请先备份；大表变更建议低峰期在线 DDL。
-- 注意：global keyspace 与 player_sharded keyspace 需分别在对应目标库/keyspace 执行。

-- ========== global keyspace ==========
CREATE TABLE IF NOT EXISTS stage_meta (
    stage_id                 INT          NOT NULL,
    name                     VARCHAR(128) NOT NULL DEFAULT '',
    chapter_id               INT          NOT NULL DEFAULT 0,
    chapter_name             VARCHAR(128) NOT NULL DEFAULT '',
    chapter_order            INT          NOT NULL DEFAULT 0,
    stage_order              INT          NOT NULL DEFAULT 0,
    unlock_prev_stage_id     INT          NOT NULL DEFAULT 0,
    unlock_prev_stars        INT          NOT NULL DEFAULT 0,
    first_clear_reward_json  TEXT         NULL,
    star_rewards_json        TEXT         NULL,
    enabled                  TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at               DATETIME(3)  NULL,
    PRIMARY KEY (stage_id),
    KEY idx_stage_meta_order (chapter_order, stage_order)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS tower_level_config (
    tower_id                  INT          NOT NULL,
    max_level                 INT          NOT NULL DEFAULT 1,
    unlock_cost               BIGINT       NOT NULL DEFAULT 0,
    unlock_currency           VARCHAR(32)  NOT NULL DEFAULT 'gold',
    upgrade_cost_base         BIGINT       NOT NULL DEFAULT 0,
    upgrade_cost_step         BIGINT       NOT NULL DEFAULT 0,
    upgrade_currency          VARCHAR(32)  NOT NULL DEFAULT 'gold',
    damage_growth_bp          BIGINT       NOT NULL DEFAULT 0,
    range_growth_bp           BIGINT       NOT NULL DEFAULT 0,
    interval_reduction_ticks  INT          NOT NULL DEFAULT 0,
    updated_at                DATETIME(3)  NULL,
    PRIMARY KEY (tower_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS shop_product (
    product_id   VARCHAR(64)  NOT NULL,
    name         VARCHAR(128) NOT NULL DEFAULT '',
    description  VARCHAR(255) NOT NULL DEFAULT '',
    currency     VARCHAR(16)  NOT NULL DEFAULT 'gold',
    price        BIGINT       NOT NULL DEFAULT 0,
    reward_json  TEXT         NULL,
    limit_type   VARCHAR(16)  NOT NULL DEFAULT 'none',
    limit_count  INT          NOT NULL DEFAULT 0,
    start_at     BIGINT       NOT NULL DEFAULT 0,
    end_at       BIGINT       NOT NULL DEFAULT 0,
    sort_order   INT          NOT NULL DEFAULT 0,
    enabled      TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at   DATETIME(3)  NULL,
    PRIMARY KEY (product_id),
    KEY idx_shop_product_order (sort_order)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS item_config (
    item_id      INT          NOT NULL,
    name         VARCHAR(128) NOT NULL DEFAULT '',
    description  VARCHAR(255) NOT NULL DEFAULT '',
    effect_json  TEXT         NULL,
    enabled      TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at   DATETIME(3)  NULL,
    PRIMARY KEY (item_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- ========== player_sharded keyspace ==========
CREATE TABLE IF NOT EXISTS diamond_account (
    player_id  BIGINT      NOT NULL,
    balance    BIGINT      NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS diamond_ledger (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    player_id     BIGINT       NOT NULL,
    biz_type      VARCHAR(32)  NOT NULL,
    biz_id        VARCHAR(128) NOT NULL,
    amount        BIGINT       NOT NULL DEFAULT 0,
    balance_after BIGINT       NOT NULL DEFAULT 0,
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_diamond_biz (player_id, biz_type, biz_id),
    KEY idx_diamond_ledger_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS stage_reward_claim (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    player_id  BIGINT       NOT NULL,
    stage_id   INT          NOT NULL DEFAULT 0,
    claim_type VARCHAR(32)  NOT NULL DEFAULT '',
    biz_id     VARCHAR(128) NOT NULL DEFAULT '',
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_stage_reward_biz (player_id, biz_id),
    KEY idx_stage_reward_stage (stage_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS tower_upgrade_ledger (
    id         BIGINT      NOT NULL AUTO_INCREMENT,
    player_id  BIGINT      NOT NULL,
    biz_id     VARCHAR(64) NOT NULL,
    tower_id   INT         NOT NULL DEFAULT 0,
    from_level INT         NOT NULL DEFAULT 0,
    to_level   INT         NOT NULL DEFAULT 0,
    cost       BIGINT      NOT NULL DEFAULT 0,
    currency   VARCHAR(32) NOT NULL DEFAULT 'gold',
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_tower_upgrade_biz (player_id, biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS item_use_ledger (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    player_id  BIGINT       NOT NULL,
    biz_id     VARCHAR(128) NOT NULL,
    item_id    INT          NOT NULL DEFAULT 0,
    `count`    BIGINT       NOT NULL DEFAULT 0,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_item_use_biz (player_id, biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS shop_order (
    id           VARCHAR(64)  NOT NULL,
    player_id    BIGINT       NOT NULL,
    biz_id       VARCHAR(64)  NOT NULL,
    product_id   VARCHAR(64)  NOT NULL,
    currency     VARCHAR(16)  NOT NULL DEFAULT 'gold',
    price        BIGINT       NOT NULL DEFAULT 0,
    reward_json  TEXT         NULL,
    status       VARCHAR(16)  NOT NULL DEFAULT 'created',
    reason       VARCHAR(128) NOT NULL DEFAULT '',
    retry_count  INT          NOT NULL DEFAULT 0,
    limit_period VARCHAR(32)  NOT NULL DEFAULT '',
    created_at   DATETIME(3)  NULL,
    updated_at   DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_shop_order_biz (player_id, biz_id),
    KEY idx_shop_order_player_product (player_id, product_id),
    KEY idx_shop_order_status_updated (status, updated_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS shop_purchase_limit (
    player_id  BIGINT      NOT NULL,
    product_id VARCHAR(64) NOT NULL,
    period_key VARCHAR(32) NOT NULL,
    used       INT         NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, product_id, period_key)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
