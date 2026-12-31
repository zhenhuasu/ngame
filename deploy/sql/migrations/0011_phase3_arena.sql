-- 阶段三异步竞技场：真实阵容攻防、赛季积分、战报与赛季结算发奖。
-- 执行前请确认：
--   * global keyspace：新增 arena_season、arena_defense、arena_challenge、arena_daily_counter、
--     arena_player_rating、arena_rating_log、arena_season_reward、arena_season_snapshot。
-- 竞技场业务表统一落 global keyspace，避免跨玩家挑战/战报/赛季榜查询产生分布式事务；
-- 资金与道具发放仍走 wallet/player/inventory 幂等接口。
-- 所有表使用 CREATE TABLE IF NOT EXISTS，可重复执行。

-- ===== global keyspace =====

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
    KEY idx_arena_rating_season (season_id, rating, player_id)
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
