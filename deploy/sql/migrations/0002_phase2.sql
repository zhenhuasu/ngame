-- 阶段二存量库迁移（仅在已有旧表结构的 MySQL 上执行一次）。
-- 新库直接使用 deploy/sql/schema/global.sql 与 player_sharded.sql 即可。
-- 执行前请先备份；大表变更建议使用 gh-ost/pt-osc 或低峰期在线 DDL。

-- 1. mail 增加 player_id 作为分片键，并将幂等唯一键改为 (player_id, biz_id)
ALTER TABLE mail
    ADD COLUMN player_id BIGINT NOT NULL DEFAULT 0 AFTER title,
    ADD KEY idx_mail_player_id (player_id);

UPDATE mail m
    JOIN player_mail pm ON pm.mail_id = m.id
SET m.player_id = pm.player_id
WHERE m.player_id = 0;

ALTER TABLE mail
    DROP INDEX idx_mail_biz,
    ADD UNIQUE KEY idx_mail_biz (player_id, biz_id);

-- 2. player_mail 唯一键调整为 (player_id, mail_id)，分片键前置
ALTER TABLE player_mail
    DROP INDEX idx_player_mail,
    ADD UNIQUE KEY idx_player_mail (player_id, mail_id);

-- 3. battle_record 唯一约束改为 (player_id, battle_id)，并补充复合查询索引
ALTER TABLE battle_record
    DROP INDEX idx_battle_record_battle_id,
    ADD UNIQUE KEY idx_battle_player (player_id, battle_id),
    ADD KEY idx_battle_record_created_at (created_at),
    ADD KEY idx_battle_player_created (player_id, created_at),
    ADD KEY idx_battle_stage_created (stage_id, created_at);

-- 4. risk_event 复合索引（后台按玩家/类型+时间查询，支撑归档清理）
ALTER TABLE risk_event
    ADD KEY idx_risk_player_created (player_id, created_at),
    ADD KEY idx_risk_type_created (event_type, created_at);

-- 5. 清理任务按时间条件分批删除所需的单列索引
ALTER TABLE payment_callback
    ADD KEY idx_payment_callback_created_at (created_at);

ALTER TABLE gold_ledger
    ADD KEY idx_gold_ledger_created_at (created_at);

-- 6. outbox_event 增加 Kafka 分区键、relay 复合索引与已发布清理索引
ALTER TABLE outbox_event
    ADD COLUMN partition_key VARCHAR(64) NOT NULL DEFAULT '' AFTER subject,
    DROP INDEX idx_outbox_event_status,
    DROP INDEX idx_outbox_event_next_retry_at,
    ADD KEY idx_outbox_status_retry (status, next_retry_at),
    ADD KEY idx_outbox_published_at (published_at);
