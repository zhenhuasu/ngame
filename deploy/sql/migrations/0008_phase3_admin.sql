-- 阶段三批次 A：GM 后台审计日志与账号禁言字段存量库迁移。
-- 说明：account 与 admin_audit_log 均在 global keyspace 执行；account 为高频核心表，
-- 上线前请评估行数并在低峰期使用在线 DDL（或 gh-ost/pt-osc）。

-- ===== global keyspace =====
ALTER TABLE account
    ADD COLUMN mute_until BIGINT NOT NULL DEFAULT 0 AFTER session_version;

CREATE TABLE IF NOT EXISTS admin_audit_log (
    id            BIGINT       NOT NULL AUTO_INCREMENT,
    action        VARCHAR(64)  NOT NULL,
    target_type   VARCHAR(32)  NOT NULL DEFAULT '',
    target_id     BIGINT       NOT NULL DEFAULT 0,
    operator      VARCHAR(64)  NOT NULL DEFAULT '',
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
