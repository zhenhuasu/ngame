-- 阶段三批次 D：社交服务（好友/体力互赠、公会、助战、聊天短轮询、公会 Boss 与世界 Boss）。
-- 执行前请确认：
--   * player_sharded keyspace：新增 stamina_account、stamina_ledger（wallet 第三币种 stamina）。
--   * global keyspace：新增 friend_relation、friend_request、friend_blacklist、friend_gift、
--     guild、guild_member、guild_application、guild_donation、chat_message、chat_report、
--     boss_instance、boss_damage、boss_challenge、boss_reward、assist_usage。
-- 社交业务表统一落 global keyspace，避免跨分片事务；所有表使用 CREATE TABLE IF NOT EXISTS，可重复执行。

-- ===== player_sharded keyspace =====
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

-- ===== global keyspace =====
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
