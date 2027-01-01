-- outbox relay 两阶段改造：新增租约锁字段，把“抢占 → 事务外发布 → 短事务确认”拆分。
-- locked_until 为 NULL 或早于当前时间表示可被抢占；lock_owner 用于确认/失败时校验归属，
-- 防止租约过期被其他实例接管后旧实例覆盖新状态。
-- 发布确认失败时依赖租约过期后至少一次重投，消费端继续按业务幂等键去重。

ALTER TABLE outbox_event
    ADD COLUMN locked_until DATETIME(3) NULL AFTER published_at,
    ADD COLUMN lock_owner VARCHAR(64) NOT NULL DEFAULT '' AFTER locked_until,
    ADD KEY idx_outbox_claim (status, next_retry_at, locked_until);
