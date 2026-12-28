-- 阶段三批次 B：管理后台 RBAC/审批流、商店与充值退款、配置版本与发布流水。
-- 执行前请确认：
--   * global keyspace：ALTER admin_audit_log 新增 operator_id/approval_id；
--     新建 payment_refund、admin_user、admin_role、admin_user_role、admin_role_permission、
--     admin_session、admin_approval、config_version、config_release。
--   * player_sharded keyspace：新建 shop_refund（按 player_id 分片）。
-- admin_audit_log 为追加写审计表，上线前请评估行数并在低峰期执行在线 DDL。

-- ===== global keyspace =====
ALTER TABLE admin_audit_log
    ADD COLUMN operator_id BIGINT NOT NULL DEFAULT 0 AFTER operator,
    ADD COLUMN approval_id VARCHAR(64) NOT NULL DEFAULT '' AFTER operator_id;

-- 阶段三批次 B：充值退款单（global keyspace）：先扣回钱包金币再请求渠道退款，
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

-- ===== player_sharded keyspace =====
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
