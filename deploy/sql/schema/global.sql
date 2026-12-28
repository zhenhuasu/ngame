-- Vitess 全局 keyspace（unsharded）：账号、配置、支付订单与本地消息表。
-- 支付订单按 order_id 直查且流量远低于玩家类业务，放在全局 keyspace 避免跨分片 lookup；
-- 各服务 outbox_event 也可按服务独立 DB/keyspace 部署，这里给出统一结构。
-- 使用方式：生产配置 mysql.auto_migrate=false，由 DBA/迁移工具执行本文件建表。

CREATE TABLE IF NOT EXISTS account (
    id            BIGINT       NOT NULL,
    device_id     VARCHAR(64)  NULL,
    username      VARCHAR(64)  NULL,
    password_hash VARCHAR(128) NOT NULL DEFAULT '',
    status        TINYINT      NOT NULL DEFAULT 0,
    session_version BIGINT     NOT NULL DEFAULT 1,
    mute_until    BIGINT       NOT NULL DEFAULT 0,
    created_at    DATETIME(3)  NULL,
    updated_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_account_device_id (device_id),
    UNIQUE KEY idx_account_username (username)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS stage_config (
    stage_id    INT          NOT NULL,
    version     INT          NOT NULL,
    config_json TEXT         NOT NULL,
    updated_at  DATETIME(3)  NULL,
    PRIMARY KEY (stage_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS stage_config_version (
    stage_id    INT          NOT NULL,
    version     INT          NOT NULL,
    config_json TEXT         NOT NULL,
    updated_at  DATETIME(3)  NULL,
    PRIMARY KEY (stage_id, version)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS payment_order (
    id          VARCHAR(64) NOT NULL,
    player_id   BIGINT      NOT NULL,
    product_id  VARCHAR(64) NOT NULL,
    amount      BIGINT      NOT NULL DEFAULT 0,
    gold        BIGINT      NOT NULL DEFAULT 0,
    item_id     INT         NOT NULL DEFAULT 0,
    item_count  BIGINT      NOT NULL DEFAULT 0,
    status      VARCHAR(16) NOT NULL DEFAULT 'created',
    channel     VARCHAR(16) NOT NULL DEFAULT '',
    paid_at     BIGINT      NOT NULL DEFAULT 0,
    created_at  DATETIME(3) NULL,
    updated_at  DATETIME(3) NULL,
    PRIMARY KEY (id),
    KEY idx_payment_order_player_id (player_id),
    KEY idx_payment_order_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS payment_callback (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    order_id   VARCHAR(64)  NOT NULL,
    channel    VARCHAR(16)  NOT NULL DEFAULT '',
    signature  VARCHAR(128) NOT NULL,
    payload    TEXT         NULL,
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_cb_order_sig (order_id, signature),
    KEY idx_payment_callback_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS outbox_event (
    id            BIGINT       NOT NULL,
    subject       VARCHAR(128) NOT NULL,
    partition_key VARCHAR(64)  NOT NULL DEFAULT '',
    payload       LONGBLOB     NOT NULL,
    status        VARCHAR(16)  NOT NULL DEFAULT 'pending',
    retry_count   INT          NOT NULL DEFAULT 0,
    next_retry_at DATETIME(3)  NOT NULL,
    created_at    DATETIME(3)  NOT NULL,
    published_at  DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_outbox_event_subject (subject),
    KEY idx_outbox_event_status (status),
    KEY idx_outbox_event_next_retry_at (next_retry_at),
    KEY idx_outbox_status_retry (status, next_retry_at),
    KEY idx_outbox_published_at (published_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段一：关卡目录、塔养成、虚拟商店与道具效果配置（global keyspace）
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

-- 阶段二（批次 3：全服邮件与公告）global keyspace
-- 全服邮件/公告不逐玩家扇出，读取时按时间窗口/Region/渠道过滤。
CREATE TABLE IF NOT EXISTS global_mail (
    id            BIGINT       NOT NULL,
    title         VARCHAR(128) NOT NULL DEFAULT '',
    content       TEXT         NULL,
    reward_json   TEXT         NULL,
    start_at      BIGINT       NOT NULL DEFAULT 0,
    expire_at     BIGINT       NOT NULL DEFAULT 0,
    target_region VARCHAR(64)  NOT NULL DEFAULT '',
    status        VARCHAR(16)  NOT NULL DEFAULT 'active',
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_global_mail_start_at (start_at),
    KEY idx_global_mail_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS announcement (
    id         BIGINT       NOT NULL,
    title      VARCHAR(128) NOT NULL DEFAULT '',
    content    TEXT         NULL,
    start_at   BIGINT       NOT NULL DEFAULT 0,
    end_at     BIGINT       NOT NULL DEFAULT 0,
    pinned     TINYINT(1)   NOT NULL DEFAULT 0,
    channel    VARCHAR(32)  NOT NULL DEFAULT '',
    sort_order INT          NOT NULL DEFAULT 0,
    status     VARCHAR(16)  NOT NULL DEFAULT 'active',
    created_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_announcement_start_at (start_at),
    KEY idx_announcement_channel (channel),
    KEY idx_announcement_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段二（批次 4：排行榜赛季与多维榜）global keyspace
-- 赛季配置由 rank 服务加载到内存缓存；结算发奖幂等记录与历史快照用于重试和分页查询。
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

CREATE TABLE IF NOT EXISTS admin_audit_log (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    action        VARCHAR(64)  NOT NULL,
    target_type   VARCHAR(32)  NOT NULL DEFAULT '',
    target_id     BIGINT       NOT NULL DEFAULT 0,
    operator      VARCHAR(64)  NOT NULL DEFAULT '',
    operator_id   BIGINT       NOT NULL DEFAULT 0,
    approval_id   VARCHAR(64)  NOT NULL DEFAULT '',
    params_json   TEXT         NULL,
    result        VARCHAR(16)  NOT NULL DEFAULT 'success',
    error_message VARCHAR(255) NOT NULL DEFAULT '',
    client_ip     VARCHAR(64)  NOT NULL DEFAULT '',
    request_id    VARCHAR(64)  NOT NULL DEFAULT '',
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_admin_audit_action (action),
    KEY idx_admin_audit_target (target_type, target_id),
    KEY idx_admin_audit_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段三批次 B：充值退款单（global keyspace）。先扣回钱包金币再请求渠道退款，
-- wallet_refunded/channel_refunded 分别记录两步结果，支持同一 refund_id/biz_id 幂等重试补齐。
CREATE TABLE IF NOT EXISTS payment_refund (
    id                   BIGINT       NOT NULL AUTO_INCREMENT,
    refund_id            VARCHAR(64)  NOT NULL,
    order_id             VARCHAR(64)  NOT NULL,
    player_id            BIGINT       NOT NULL DEFAULT 0,
    biz_id               VARCHAR(64)  NOT NULL,
    amount               BIGINT       NOT NULL DEFAULT 0,
    gold                 BIGINT       NOT NULL DEFAULT 0,
    status               VARCHAR(16)  NOT NULL DEFAULT 'pending',
    previous_order_status VARCHAR(16) NOT NULL DEFAULT '',
    reason               VARCHAR(255) NOT NULL DEFAULT '',
    operator             VARCHAR(64)  NOT NULL DEFAULT '',
    approval_id          VARCHAR(64)  NOT NULL DEFAULT '',
    wallet_refunded      TINYINT(1)   NOT NULL DEFAULT 0,
    channel_refunded     TINYINT(1)   NOT NULL DEFAULT 0,
    channel_refund_id    VARCHAR(128) NOT NULL DEFAULT '',
    item_recovery_json   TEXT         NULL,
    error_message        VARCHAR(255) NOT NULL DEFAULT '',
    created_at           DATETIME(3)  NULL,
    updated_at           DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_payment_refund_refund_id (refund_id),
    UNIQUE KEY idx_payment_refund_order_id (order_id),
    UNIQUE KEY idx_payment_refund_biz_id (biz_id),
    KEY idx_payment_refund_player_id (player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段三批次 B：RBAC 管理员账号、角色、会话与双人审批流（均位于 global keyspace）。
CREATE TABLE IF NOT EXISTS admin_user (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    username      VARCHAR(64)  NOT NULL,
    password_hash VARCHAR(255) NOT NULL,
    display_name  VARCHAR(64)  NOT NULL DEFAULT '',
    status        VARCHAR(16)  NOT NULL DEFAULT 'active',
    token_version BIGINT       NOT NULL DEFAULT 1,
    last_login_at BIGINT       NOT NULL DEFAULT 0,
    created_at    DATETIME(3)  NULL,
    updated_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_admin_user_username (username),
    KEY idx_admin_user_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS admin_role (
    code        VARCHAR(32)  NOT NULL,
    name        VARCHAR(64)  NOT NULL DEFAULT '',
    description VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (code)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS admin_user_role (
    admin_user_id BIGINT      NOT NULL,
    role_code     VARCHAR(32) NOT NULL,
    PRIMARY KEY (admin_user_id, role_code)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS admin_role_permission (
    role_code  VARCHAR(32) NOT NULL,
    permission VARCHAR(64) NOT NULL,
    PRIMARY KEY (role_code, permission)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS admin_session (
    token_hash    VARCHAR(64) NOT NULL,
    admin_user_id BIGINT      NOT NULL,
    expires_at    DATETIME(3) NOT NULL,
    revoked_at    DATETIME(3) NULL,
    client_ip     VARCHAR(64) NOT NULL DEFAULT '',
    user_agent    VARCHAR(255) NOT NULL DEFAULT '',
    created_at    DATETIME(3) NULL,
    PRIMARY KEY (token_hash),
    KEY idx_admin_session_admin_user_id (admin_user_id),
    KEY idx_admin_session_expires_at (expires_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS admin_approval (
    id               BIGINT       NOT NULL AUTO_INCREMENT,
    approval_id      VARCHAR(64)  NOT NULL,
    action           VARCHAR(64)  NOT NULL,
    target_type      VARCHAR(32)  NOT NULL DEFAULT '',
    target_id        BIGINT       NOT NULL DEFAULT 0,
    biz_id           VARCHAR(128) NOT NULL,
    payload_json     TEXT         NULL,
    payload_hash     VARCHAR(64)  NOT NULL DEFAULT '',
    requested_by     VARCHAR(64)  NOT NULL DEFAULT '',
    requested_by_id  BIGINT       NOT NULL DEFAULT 0,
    status           VARCHAR(16)  NOT NULL DEFAULT 'pending',
    approver         VARCHAR(64)  NOT NULL DEFAULT '',
    approver_id      BIGINT       NOT NULL DEFAULT 0,
    approval_comment VARCHAR(255) NOT NULL DEFAULT '',
    expires_at       BIGINT       NOT NULL DEFAULT 0,
    executed_at      BIGINT       NOT NULL DEFAULT 0,
    result_json      TEXT         NULL,
    error_message    VARCHAR(255) NOT NULL DEFAULT '',
    created_at       DATETIME(3)  NULL,
    updated_at       DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_admin_approval_approval_id (approval_id),
    UNIQUE KEY idx_admin_approval_action_biz (action, biz_id),
    KEY idx_admin_approval_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 阶段三批次 B：非关卡配置历史版本快照与发布流水（关卡继续使用 stage_config_version）。
CREATE TABLE IF NOT EXISTS config_version (
    config_type  VARCHAR(32) NOT NULL,
    config_key   VARCHAR(64) NOT NULL,
    version      INT         NOT NULL,
    content_json MEDIUMTEXT  NULL,
    operator     VARCHAR(64) NOT NULL DEFAULT '',
    approval_id  VARCHAR(64) NOT NULL DEFAULT '',
    reason       VARCHAR(255) NOT NULL DEFAULT '',
    created_at   DATETIME(3) NULL,
    PRIMARY KEY (config_type, config_key, version)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS config_release (
    id           BIGINT       NOT NULL AUTO_INCREMENT,
    config_type  VARCHAR(32)  NOT NULL,
    config_key   VARCHAR(64)  NOT NULL,
    action       VARCHAR(16)  NOT NULL,
    from_version INT          NOT NULL DEFAULT 0,
    to_version   INT          NOT NULL DEFAULT 0,
    operator     VARCHAR(64)  NOT NULL DEFAULT '',
    approval_id  VARCHAR(64)  NOT NULL DEFAULT '',
    reason       VARCHAR(255) NOT NULL DEFAULT '',
    request_id   VARCHAR(64)  NOT NULL DEFAULT '',
    created_at   DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_config_release_created_at (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
