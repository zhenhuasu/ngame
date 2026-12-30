-- Vitess 玩家分片 keyspace：所有表均以 player_id（player 表为 id）作为 hash vindex，
-- 同一玩家的金币账本、背包、邮件、进度、战斗记录落同一分片，单玩家事务不跨分片。
--
-- 注意：
-- 1. 分片内 AUTO_INCREMENT 表在 Vitess 中需配置 sequence 或由应用层雪花 ID 替代；
-- 2. gold_ledger 仅保留幂等唯一索引，避免高频写入放大；
-- 3. 生产由 SQL 迁移执行建表，服务配置 mysql.auto_migrate=false。

CREATE TABLE IF NOT EXISTS player (
    id         BIGINT      NOT NULL,
    account_id BIGINT      NOT NULL DEFAULT 0,
    nickname   VARCHAR(64) NOT NULL DEFAULT '',
    avatar     VARCHAR(255) NOT NULL DEFAULT '',
    nickname_updated_at BIGINT NOT NULL DEFAULT 0,
    level      INT         NOT NULL DEFAULT 1,
    exp        BIGINT      NOT NULL DEFAULT 0,
    gold       BIGINT      NOT NULL DEFAULT 0,
    diamond    BIGINT      NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS stage_progress (
    player_id  BIGINT      NOT NULL,
    stage_id   INT         NOT NULL,
    stars      INT         NOT NULL DEFAULT 0,
    best_ticks INT         NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, stage_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS reward_ledger (
    id         BIGINT      NOT NULL AUTO_INCREMENT,
    player_id  BIGINT      NOT NULL,
    biz_id     VARCHAR(64) NOT NULL,
    gold       BIGINT      NOT NULL DEFAULT 0,
    diamond    BIGINT      NOT NULL DEFAULT 0,
    exp        BIGINT      NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_reward_biz (player_id, biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_item (
    player_id  BIGINT      NOT NULL,
    item_id    INT         NOT NULL,
    `count`    BIGINT      NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, item_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_tower (
    player_id  BIGINT      NOT NULL,
    tower_id   INT         NOT NULL,
    level      INT         NOT NULL DEFAULT 1,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, tower_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS inventory_ledger (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    player_id  BIGINT       NOT NULL,
    biz_id     VARCHAR(128) NOT NULL,
    item_id    INT          NOT NULL DEFAULT 0,
    `count`    BIGINT       NOT NULL DEFAULT 0,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_inventory_biz (player_id, biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gold_account (
    player_id  BIGINT      NOT NULL,
    balance    BIGINT      NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS gold_ledger (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    player_id     BIGINT       NOT NULL,
    biz_type      VARCHAR(32)  NOT NULL,
    biz_id        VARCHAR(128) NOT NULL,
    amount        BIGINT       NOT NULL DEFAULT 0,
    balance_after BIGINT       NOT NULL DEFAULT 0,
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_gold_biz (player_id, biz_type, biz_id),
    KEY idx_gold_ledger_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS mail (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    title      VARCHAR(128) NOT NULL DEFAULT '',
    player_id  BIGINT       NOT NULL,
    content    TEXT         NULL,
    gold       BIGINT       NOT NULL DEFAULT 0,
    diamond    BIGINT       NOT NULL DEFAULT 0,
    item_id    INT          NOT NULL DEFAULT 0,
    item_count BIGINT       NOT NULL DEFAULT 0,
    expire_at  BIGINT       NOT NULL DEFAULT 0,
    biz_id     VARCHAR(128) NULL,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_mail_biz (player_id, biz_id),
    KEY idx_mail_player_id (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS player_mail (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    mail_id    BIGINT       NOT NULL,
    player_id  BIGINT       NOT NULL,
    is_read    TINYINT(1)   NOT NULL DEFAULT 0,
    claimed    TINYINT(1)   NOT NULL DEFAULT 0,
    status     VARCHAR(16)  NOT NULL DEFAULT 'unclaimed',
    updated_at DATETIME(3)  NULL,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_player_mail (player_id, mail_id),
    KEY idx_player_mail_player_id (player_id),
    KEY idx_player_mail_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS battle_record (
    id           BIGINT       NOT NULL,
    battle_id    VARCHAR(64)  NOT NULL,
    player_id    BIGINT       NOT NULL,
    stage_id        INT          NOT NULL DEFAULT 0,
    engine_version  INT          NOT NULL DEFAULT 1,
    seed            BIGINT UNSIGNED NOT NULL DEFAULT 0,
    actions_json    TEXT         NULL,
    result_json     TEXT         NULL,
    verified        TINYINT(1)   NOT NULL DEFAULT 0,
    verify_mode     VARCHAR(16)  NOT NULL DEFAULT '',
    created_at      DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_battle_player (player_id, battle_id),
    KEY idx_battle_record_created_at (created_at),
    KEY idx_battle_player_created (player_id, created_at),
    KEY idx_battle_stage_created (stage_id, created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS risk_event (
    id         BIGINT      NOT NULL,
    event_type VARCHAR(32) NOT NULL DEFAULT '',
    player_id  BIGINT      NOT NULL DEFAULT 0,
    battle_id  VARCHAR(64) NOT NULL DEFAULT '',
    severity   VARCHAR(16) NOT NULL DEFAULT '',
    detail     TEXT        NULL,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    KEY idx_risk_event_event_type (event_type),
    KEY idx_risk_event_player_id (player_id),
    KEY idx_risk_event_battle_id (battle_id),
    KEY idx_risk_player_created (player_id, created_at),
    KEY idx_risk_type_created (event_type, created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段一：钻石账本（与金币账本分表，语义一致，唯一键保证幂等）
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

-- 阶段二（批次 3：全服邮件懒创建领取状态）player_sharded keyspace
-- 以 (player_id, global_mail_id) 主键同时承载分片路由与领取幂等。
CREATE TABLE IF NOT EXISTS global_mail_claim (
    player_id      BIGINT      NOT NULL,
    global_mail_id BIGINT      NOT NULL,
    is_read        TINYINT(1)  NOT NULL DEFAULT 0,
    status         VARCHAR(16) NOT NULL DEFAULT 'unclaimed',
    claimed_at     BIGINT      NOT NULL DEFAULT 0,
    updated_at     DATETIME(3) NULL,
    created_at     DATETIME(3) NULL,
    PRIMARY KEY (player_id, global_mail_id),
    KEY idx_global_mail_claim_claimed_at (claimed_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段三批次 B：商店订单整单退款单（player_sharded，按 player_id 分片）。
-- 同一订单只允许一个退款单，同一 biz_id 幂等重试返回同一记录；
-- 奖励默认只记录成本快照不自动回收，避免从玩家已消耗资产中扣回造成负余额。
CREATE TABLE IF NOT EXISTS shop_refund (
    refund_id             VARCHAR(64)  NOT NULL,
    order_id              VARCHAR(64)  NOT NULL,
    player_id             BIGINT       NOT NULL,
    biz_id                VARCHAR(64)  NOT NULL,
    amount                BIGINT       NOT NULL DEFAULT 0,
    currency              VARCHAR(16)  NOT NULL DEFAULT 'gold',
    status                VARCHAR(16)  NOT NULL DEFAULT 'pending',
    previous_order_status VARCHAR(16)  NOT NULL DEFAULT '',
    reason                VARCHAR(255) NOT NULL DEFAULT '',
    operator              VARCHAR(64)  NOT NULL DEFAULT '',
    approval_id           VARCHAR(64)  NOT NULL DEFAULT '',
    reward_recovery_json  TEXT         NULL,
    cost_json             TEXT         NULL,
    error_message         VARCHAR(255) NOT NULL DEFAULT '',
    created_at            DATETIME(3)  NULL,
    updated_at            DATETIME(3)  NULL,
    PRIMARY KEY (refund_id),
    UNIQUE KEY idx_shop_refund_order (player_id, order_id),
    UNIQUE KEY idx_shop_refund_biz (player_id, biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段三批次 D：体力钱包表（stamina 币种）
-- 体力账户与流水：与金币/钻石账本同构，(player_id, biz_type, biz_id) 唯一键保证赠礼/奖励重试幂等。
CREATE TABLE IF NOT EXISTS stamina_account (
    player_id  BIGINT      NOT NULL,
    balance    BIGINT      NOT NULL DEFAULT 0,
    updated_at DATETIME(3) NULL,
    PRIMARY KEY (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS stamina_ledger (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    player_id     BIGINT       NOT NULL,
    biz_type      VARCHAR(32)  NOT NULL,
    biz_id        VARCHAR(128) NOT NULL,
    amount        BIGINT       NOT NULL DEFAULT 0,
    balance_after BIGINT       NOT NULL DEFAULT 0,
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_stamina_biz (player_id, biz_type, biz_id),
    KEY idx_stamina_ledger_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
