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
    locked_until  DATETIME(3)  NULL,
    lock_owner    VARCHAR(64)  NOT NULL DEFAULT '',
    PRIMARY KEY (id),
    KEY idx_outbox_event_subject (subject),
    KEY idx_outbox_event_status (status),
    KEY idx_outbox_event_next_retry_at (next_retry_at),
    KEY idx_outbox_status_retry (status, next_retry_at),
    KEY idx_outbox_published_at (published_at),
    KEY idx_outbox_claim (status, next_retry_at, locked_until)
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

-- 阶段三批次 D：社交业务表（好友/公会/聊天/Boss/助战）
-- 好友关系采用双向双行，按 player_id 主键前缀直接分页，列表查询不需要 OR。
CREATE TABLE IF NOT EXISTS friend_relation (
    player_id  BIGINT      NOT NULL,
    friend_id  BIGINT      NOT NULL,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (player_id, friend_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 好友申请：同一对方向只保留一条，被拒绝后可复用记录重新发起。
CREATE TABLE IF NOT EXISTS friend_request (
    id              BIGINT       NOT NULL AUTO_INCREMENT,
    from_player_id  BIGINT       NOT NULL,
    to_player_id    BIGINT       NOT NULL,
    message         VARCHAR(255) NOT NULL DEFAULT '',
    status          VARCHAR(16)  NOT NULL DEFAULT 'pending',
    created_at      DATETIME(3)  NULL,
    updated_at      DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_friend_req_pair (from_player_id, to_player_id),
    KEY idx_friend_request_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 单向黑名单：拉黑后禁止加好友、赠礼与助战。
CREATE TABLE IF NOT EXISTS friend_blacklist (
    player_id         BIGINT       NOT NULL,
    blocked_player_id BIGINT       NOT NULL,
    reason            VARCHAR(255) NOT NULL DEFAULT '',
    created_at        DATETIME(3)  NULL,
    PRIMARY KEY (player_id, blocked_player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 每日好友体力互赠：(from_player_id,to_player_id,gift_date) 唯一，
-- biz_id 与 wallet 入账幂等同键，发放失败后重试不重复入账。
CREATE TABLE IF NOT EXISTS friend_gift (
    id             BIGINT       NOT NULL AUTO_INCREMENT,
    from_player_id BIGINT       NOT NULL,
    to_player_id   BIGINT       NOT NULL,
    gift_date      VARCHAR(8)   NOT NULL,
    amount         BIGINT       NOT NULL DEFAULT 0,
    status         VARCHAR(16)  NOT NULL DEFAULT 'pending',
    biz_id         VARCHAR(128) NOT NULL,
    created_at     DATETIME(3)  NULL,
    updated_at     DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_friend_gift_daily (from_player_id, to_player_id, gift_date),
    UNIQUE KEY idx_friend_gift_biz_id (biz_id),
    KEY idx_friend_gift_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 公会实体与成员：guild_member 以 player_id 为主键保证一人只在一个公会。
CREATE TABLE IF NOT EXISTS guild (
    id           BIGINT       NOT NULL,
    name         VARCHAR(64)  NOT NULL,
    notice       VARCHAR(512) NOT NULL DEFAULT '',
    leader_id    BIGINT       NOT NULL DEFAULT 0,
    level        INT          NOT NULL DEFAULT 1,
    exp          BIGINT       NOT NULL DEFAULT 0,
    member_count INT          NOT NULL DEFAULT 1,
    max_members  INT          NOT NULL DEFAULT 50,
    join_type    VARCHAR(16)  NOT NULL DEFAULT 'open',
    status       VARCHAR(16)  NOT NULL DEFAULT 'active',
    created_at   DATETIME(3)  NULL,
    updated_at   DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_guild_name (name),
    KEY idx_guild_leader_id (leader_id),
    KEY idx_guild_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS guild_member (
    player_id    BIGINT      NOT NULL,
    guild_id     BIGINT      NOT NULL,
    role         VARCHAR(16) NOT NULL DEFAULT 'member',
    contribution BIGINT      NOT NULL DEFAULT 0,
    joined_at    DATETIME(3) NULL,
    PRIMARY KEY (player_id),
    KEY idx_guild_member_guild_id (guild_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS guild_application (
    id         BIGINT       NOT NULL AUTO_INCREMENT,
    guild_id   BIGINT       NOT NULL,
    player_id  BIGINT       NOT NULL,
    message    VARCHAR(255) NOT NULL DEFAULT '',
    status     VARCHAR(16)  NOT NULL DEFAULT 'pending',
    created_at DATETIME(3)  NULL,
    updated_at DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_guild_app_pair (guild_id, player_id),
    KEY idx_guild_application_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 每日公会金币捐献：唯一键保证同一玩家每日只扣一次，
-- 先 pending 占位再调 wallet 幂等扣款，成功后置 paid 并累计贡献/经验。
CREATE TABLE IF NOT EXISTS guild_donation (
    id           BIGINT       NOT NULL AUTO_INCREMENT,
    player_id    BIGINT       NOT NULL,
    donate_date  VARCHAR(8)   NOT NULL,
    guild_id     BIGINT       NOT NULL DEFAULT 0,
    gold         BIGINT       NOT NULL DEFAULT 0,
    exp_gain     BIGINT       NOT NULL DEFAULT 0,
    contribution BIGINT       NOT NULL DEFAULT 0,
    biz_id       VARCHAR(128) NOT NULL,
    status       VARCHAR(16)  NOT NULL DEFAULT 'pending',
    created_at   DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_guild_donation_daily (player_id, donate_date),
    UNIQUE KEY idx_guild_donation_biz_id (biz_id),
    KEY idx_guild_donation_guild_id (guild_id),
    KEY idx_guild_donation_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 聊天消息：ID 使用雪花号非自增；频道枚举 world/guild/system，软删除保留审计轨迹。
CREATE TABLE IF NOT EXISTS chat_message (
    id            BIGINT       NOT NULL,
    channel       VARCHAR(16)  NOT NULL,
    guild_id      BIGINT       NOT NULL DEFAULT 0,
    sender_id     BIGINT       NOT NULL DEFAULT 0,
    sender_name   VARCHAR(64)  NOT NULL DEFAULT '',
    content       VARCHAR(512) NOT NULL DEFAULT '',
    status        VARCHAR(16)  NOT NULL DEFAULT 'normal',
    deleted_by    BIGINT       NOT NULL DEFAULT 0,
    delete_reason VARCHAR(255) NOT NULL DEFAULT '',
    created_at    DATETIME(3)  NULL,
    PRIMARY KEY (id),
    KEY idx_chat_channel_id (channel, created_at),
    KEY idx_chat_guild_id (guild_id),
    KEY idx_chat_sender_id (sender_id),
    KEY idx_chat_status (status),
    KEY idx_chat_created (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS chat_report (
    id          BIGINT       NOT NULL AUTO_INCREMENT,
    message_id  BIGINT       NOT NULL,
    reporter_id BIGINT       NOT NULL,
    reason      VARCHAR(255) NOT NULL DEFAULT '',
    status      VARCHAR(16)  NOT NULL DEFAULT 'pending',
    handler     VARCHAR(64)  NOT NULL DEFAULT '',
    remark      VARCHAR(255) NOT NULL DEFAULT '',
    created_at  DATETIME(3)  NULL,
    updated_at  DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_chat_report_msg_user (message_id, reporter_id),
    KEY idx_chat_report_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Boss 实例：HP 以 Redis Lua 为主、本表保存快照支持故障修复；
-- 奖励规则与时间窗由管理端创建时固化，便于审计。
CREATE TABLE IF NOT EXISTS boss_instance (
    boss_id                      VARCHAR(64)  NOT NULL,
    scope                        VARCHAR(16)  NOT NULL DEFAULT 'world',
    guild_id                     BIGINT       NOT NULL DEFAULT 0,
    name                         VARCHAR(128) NOT NULL DEFAULT '',
    level                        INT          NOT NULL DEFAULT 1,
    max_hp                       BIGINT       NOT NULL DEFAULT 0,
    hp                           BIGINT       NOT NULL DEFAULT 0,
    stage_id                     INT          NOT NULL DEFAULT 0,
    damage_base                  BIGINT       NOT NULL DEFAULT 0,
    damage_per_star              BIGINT       NOT NULL DEFAULT 0,
    damage_per_kill              BIGINT       NOT NULL DEFAULT 0,
    win_bonus                    BIGINT       NOT NULL DEFAULT 0,
    max_challenges_per_day       INT          NOT NULL DEFAULT 0,
    start_at                     BIGINT       NOT NULL DEFAULT 0,
    end_at                       BIGINT       NOT NULL DEFAULT 0,
    status                       VARCHAR(16)  NOT NULL DEFAULT 'active',
    participation_reward_json    TEXT         NULL,
    rank_rewards_json            TEXT         NULL,
    last_hit_reward_json         TEXT         NULL,
    created_by_id                BIGINT       NOT NULL DEFAULT 0,
    created_by                   VARCHAR(64)  NOT NULL DEFAULT '',
    create_reason                VARCHAR(255) NOT NULL DEFAULT '',
    request_id                   VARCHAR(64)  NOT NULL DEFAULT '',
    settled_at                   BIGINT       NOT NULL DEFAULT 0,
    created_at                   DATETIME(3)  NULL,
    updated_at                   DATETIME(3)  NULL,
    PRIMARY KEY (boss_id),
    KEY idx_boss_instance_scope (scope),
    KEY idx_boss_instance_guild_id (guild_id),
    KEY idx_boss_instance_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Boss 伤害：battle_id 唯一，battle.settled 至少一次投递重投不会重复累计伤害。
CREATE TABLE IF NOT EXISTS boss_damage (
    id         BIGINT      NOT NULL AUTO_INCREMENT,
    boss_id    VARCHAR(64) NOT NULL,
    player_id  BIGINT      NOT NULL,
    battle_id  VARCHAR(64) NOT NULL,
    damage     BIGINT      NOT NULL DEFAULT 0,
    stars      INT         NOT NULL DEFAULT 0,
    killed     INT         NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_boss_damage_battle_id (battle_id),
    KEY idx_boss_damage_boss (boss_id, created_at),
    KEY idx_boss_damage_player (player_id, created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Boss 挑战开局记录：用于每日挑战次数限制与战斗归属追踪。
CREATE TABLE IF NOT EXISTS boss_challenge (
    id             BIGINT      NOT NULL,
    boss_id        VARCHAR(64) NOT NULL,
    player_id      BIGINT      NOT NULL,
    challenge_date VARCHAR(8)  NOT NULL,
    battle_id      VARCHAR(64) NOT NULL,
    created_at     DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_boss_challenge_battle_id (battle_id),
    KEY idx_boss_challenge_daily (boss_id, player_id, challenge_date)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- Boss 结算奖励：唯一键 + 稳定 biz_id 保证结算重跑/多副本选主不重复发奖。
CREATE TABLE IF NOT EXISTS boss_reward (
    id          BIGINT       NOT NULL AUTO_INCREMENT,
    boss_id     VARCHAR(64)  NOT NULL,
    player_id   BIGINT       NOT NULL,
    reward_type VARCHAR(16)  NOT NULL,
    biz_id      VARCHAR(128) NOT NULL,
    reward_json TEXT         NULL,
    status      VARCHAR(16)  NOT NULL DEFAULT 'pending',
    created_at  DATETIME(3)  NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_boss_reward_unique (boss_id, player_id, reward_type),
    UNIQUE KEY idx_boss_reward_biz_id (biz_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 每日助战次数：依赖唯一主键在事务中原子占用/归还。
CREATE TABLE IF NOT EXISTS assist_usage (
    player_id   BIGINT      NOT NULL,
    assist_date VARCHAR(8)  NOT NULL,
    used        INT         NOT NULL DEFAULT 0,
    updated_at  DATETIME(3) NULL,
    PRIMARY KEY (player_id, assist_date)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- ===== 异步竞技场（arena 服务，global keyspace）=====
-- 赛季配置：积分规则、每日次数与奖励规则在创建时固化，避免赛季中途调整影响已发生挑战。
CREATE TABLE IF NOT EXISTS arena_season (
    season_id          BIGINT       NOT NULL,
    name               VARCHAR(128) NOT NULL DEFAULT '',
    start_at           BIGINT       NOT NULL DEFAULT 0,
    end_at             BIGINT       NOT NULL DEFAULT 0,
    status             VARCHAR(16)  NOT NULL DEFAULT 'active',
    stage_id           INT          NOT NULL DEFAULT 0,
    daily_challenges   INT          NOT NULL DEFAULT 0,
    win_points         INT          NOT NULL DEFAULT 0,
    lose_points        INT          NOT NULL DEFAULT 0,
    defense_win_points INT          NOT NULL DEFAULT 0,
    defense_daily_cap  INT          NOT NULL DEFAULT 0,
    reward_rules_json  TEXT         NULL,
    top_n              INT          NOT NULL DEFAULT 0,
    settled_at         BIGINT       NOT NULL DEFAULT 0,
    created_at         DATETIME(3)  NULL,
    updated_at         DATETIME(3)  NULL,
    PRIMARY KEY (season_id),
    KEY idx_arena_season_status (status, end_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 防守阵容版本化快照：(player_id, season_id, version) 唯一，旧版本保留供在途挑战与战报引用；
-- 塔等级由服务端按 inventory 真实库存覆盖后写入 towers_json，不信任客户端上报值。
CREATE TABLE IF NOT EXISTS arena_defense (
    id             BIGINT      NOT NULL AUTO_INCREMENT,
    player_id      BIGINT      NOT NULL,
    season_id      BIGINT      NOT NULL,
    version        INT         NOT NULL DEFAULT 0,
    stage_id       INT         NOT NULL DEFAULT 0,
    towers_json    TEXT        NULL,
    skill_ids_json TEXT        NULL,
    is_current     TINYINT(1)  NOT NULL DEFAULT 0,
    created_at     DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_arena_defense_ver (player_id, season_id, version),
    KEY idx_arena_defense_player (player_id),
    KEY idx_arena_defense_season (season_id),
    KEY idx_arena_defense_current (season_id, player_id, is_current)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 挑战记录与回放摘要：battle_id 关联 battle 服务战斗态，结算事件按 challenge_id/battle_id 校验，
-- 状态 pending→settled/failed/expired 保证事件重复投递只生效一次。
CREATE TABLE IF NOT EXISTS arena_challenge (
    challenge_id          BIGINT       NOT NULL,
    season_id             BIGINT       NOT NULL,
    attacker_id           BIGINT       NOT NULL,
    defender_id           BIGINT       NOT NULL,
    defense_version       INT          NOT NULL DEFAULT 0,
    stage_id              INT          NOT NULL DEFAULT 0,
    seed                  BIGINT UNSIGNED NOT NULL DEFAULT 0,
    battle_id             VARCHAR(64)  NOT NULL DEFAULT '',
    status                VARCHAR(16)  NOT NULL DEFAULT 'pending',
    attacker_won          TINYINT(1)   NOT NULL DEFAULT 0,
    destroyed_towers      INT          NOT NULL DEFAULT 0,
    defense_base_hp       BIGINT       NOT NULL DEFAULT 0,
    attacker_rating_delta INT          NOT NULL DEFAULT 0,
    defender_rating_delta INT          NOT NULL DEFAULT 0,
    summary               VARCHAR(255) NOT NULL DEFAULT '',
    created_at            DATETIME(3)  NULL,
    settled_at            BIGINT       NOT NULL DEFAULT 0,
    PRIMARY KEY (challenge_id),
    KEY idx_arena_challenge_season (season_id, status),
    KEY idx_arena_challenge_attacker (attacker_id, season_id, created_at),
    KEY idx_arena_challenge_defender (defender_id, season_id, created_at),
    KEY idx_arena_challenge_battle (battle_id),
    KEY idx_arena_challenge_created (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 每日挑战次数：唯一键 (season_id, player_id, counter_day) 配合事务条件更新保证并发不超发。
CREATE TABLE IF NOT EXISTS arena_daily_counter (
    id          BIGINT      NOT NULL AUTO_INCREMENT,
    season_id   BIGINT      NOT NULL,
    player_id   BIGINT      NOT NULL,
    counter_day VARCHAR(8)  NOT NULL,
    used        INT         NOT NULL DEFAULT 0,
    updated_at  DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_arena_daily (season_id, player_id, counter_day)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 玩家赛季积分与胜负统计：DB 为权威，Redis ZSet 仅作读加速。
CREATE TABLE IF NOT EXISTS arena_player_rating (
    player_id      BIGINT      NOT NULL,
    season_id      BIGINT      NOT NULL,
    rating         INT         NOT NULL DEFAULT 0,
    wins           INT         NOT NULL DEFAULT 0,
    losses         INT         NOT NULL DEFAULT 0,
    defense_wins   INT         NOT NULL DEFAULT 0,
    defense_losses INT         NOT NULL DEFAULT 0,
    updated_at     DATETIME(3) NULL,
    PRIMARY KEY (player_id, season_id),
    KEY idx_arena_rating_season (season_id, rating DESC, player_id ASC)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 积分变动幂等流水：(challenge_id, player_id) 唯一防止重复结算加分；
-- reason 记录 arena_win/arena_lose/defense_win/arena_defense_loss，支持每日防守收益上限统计。
CREATE TABLE IF NOT EXISTS arena_rating_log (
    id           BIGINT      NOT NULL AUTO_INCREMENT,
    challenge_id BIGINT      NOT NULL,
    player_id    BIGINT      NOT NULL,
    season_id    BIGINT      NOT NULL,
    delta        INT         NOT NULL DEFAULT 0,
    reason       VARCHAR(32) NOT NULL DEFAULT '',
    created_at   DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_arena_rating_log (challenge_id, player_id),
    KEY idx_arena_rating_player (player_id, season_id, created_at),
    KEY idx_arena_rating_defense (season_id, player_id, reason, created_at),
    KEY idx_arena_rating_created (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 赛季结算奖励：(season_id, player_id) 与 biz_id 双重唯一，
-- 先占位再按稳定 biz_id 调用 wallet/player/inventory 幂等发奖，失败保留重试。
CREATE TABLE IF NOT EXISTS arena_season_reward (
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
    UNIQUE KEY idx_arena_season_reward_player (season_id, player_id),
    UNIQUE KEY idx_arena_season_reward_biz (biz_id),
    KEY idx_arena_season_reward_status (status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;

-- 赛季积分榜快照：唯一键 (season_id, board_rank) 与 (season_id, player_id) 保证结算重试幂等。
CREATE TABLE IF NOT EXISTS arena_season_snapshot (
    id         BIGINT      NOT NULL AUTO_INCREMENT,
    season_id  BIGINT      NOT NULL,
    board_rank INT         NOT NULL DEFAULT 0,
    player_id  BIGINT      NOT NULL,
    rating     INT         NOT NULL DEFAULT 0,
    created_at DATETIME(3) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY idx_arena_snapshot (season_id, board_rank),
    UNIQUE KEY idx_arena_snapshot_player (season_id, player_id)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_unicode_ci;
