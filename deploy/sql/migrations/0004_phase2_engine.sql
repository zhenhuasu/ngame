-- 阶段二（批次 1：战斗引擎扩展）存量库迁移。
-- 说明：battle_record 位于 player_sharded keyspace，请在对应目标库/keyspace 执行。
-- 战斗态（Redis battle:{id}）新增 engine_version 字段，旧战斗态缺省按版本 1 兼容。
ALTER TABLE battle_record ADD COLUMN engine_version INT NOT NULL DEFAULT 1 AFTER stage_id;
