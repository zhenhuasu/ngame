-- 阶段二（批次 3：全服邮件与公告 / 账号基础）存量库迁移。
-- 说明：account/global_mail/announcement 在 global keyspace 执行；
-- player/global_mail_claim 在 player_sharded keyspace 执行。大表 ALTER 建议低峰期在线 DDL。

-- ===== global keyspace =====
ALTER TABLE account
    ADD COLUMN session_version BIGINT NOT NULL DEFAULT 1 AFTER status;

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

-- ===== player_sharded keyspace =====
ALTER TABLE player
    ADD COLUMN avatar VARCHAR(255) NOT NULL DEFAULT '' AFTER nickname,
    ADD COLUMN nickname_updated_at BIGINT NOT NULL DEFAULT 0 AFTER avatar;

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
