# Vitess 分片接入说明（阶段二）

## 目标

- `player_sharded` keyspace：所有玩家维度表按 `player_id`（`player` 表为 `id`）hash 分片，
  同一玩家的金币账本、背包、邮件、进度、战斗记录落同一分片，单玩家事务不跨分片。
- `global` keyspace：账号、关卡配置、支付订单/回调、GM 审计与 outbox 等低频/全局查询表保持未分片，
  避免 `payment_order` 按 `order_id` 直查跨分片。
- 业务服务通过普通 MySQL 协议连接 Vitess VTGate，无需改业务 SQL 驱动：
  把 `mysql.dsn` 指向 VTGate（默认端口 `15306`），`mysql.read_dsn` 指向只读 VTGate/副本，
  并设置 `mysql.auto_migrate: false`（`AutoMigrateEnabled()` 未配置时默认 false，生产配置已显式关闭）。

## 文件说明

| 文件 | 用途 |
|---|---|
| `vschema.json` | Vitess VSchema：`hash` vindex 与两张 keyspace 的表路由定义 |
| `../sql/schema/global.sql` | `global` keyspace 建表 SQL |
| `../sql/schema/player_sharded.sql` | `player_sharded` keyspace 建表 SQL |
| `../sql/migrations/0002_phase2.sql` | 存量单库升级到阶段二表结构（加 `player_id`、复合索引） |
| `k8s/vitess-cluster.example.yaml` | Vitess Operator `VitessCluster` 示例模板 |
| `../../k8s/optional/kafka-topics.yaml` | Kafka Topic 声明示例（Strimzi） |

## 接入步骤

1. 部署 Vitess Operator，并按实际环境调整 `k8s/vitess-cluster.example.yaml`（分片数、副本、存储类、Region）。
   如暂不引入 Operator，可先用现有 MySQL 集群并手工执行 schema 文件，业务配置保持 `auto_migrate: false`。
2. 把两份 schema SQL 放入对应 Secret（`databaseInitScriptSecret`），或在已有 Vitess 上通过
   `vtctldclient ApplySchema --sql-file ...` 执行：
   ```bash
   vtctldclient --server <vtctld>:15999 ApplyVSchema \
     --vschema-file deploy/vitess/vschema.json player_sharded
   ```
   将 `player_sharded` 的 VSchema 应用后，再对 `global` keyspace 应用其表定义。
3. 存量库升级：依次执行 `deploy/sql/migrations/0002_phase2.sql`、`0003_phase1_playable.sql`、`0004_phase2_engine.sql`、`0005_phase2_retention.sql`、`0006_phase2_ops_account.sql`、`0007_phase2_rank_season.sql`、`0008_phase3_admin.sql`、`0009_phase3_admin_b.sql`、`0010_phase3_social.sql`、`0011_phase3_arena.sql`、`0012_outbox_lease.sql`；新库直接使用 `schema/*.sql`。
   `0012_outbox_lease.sql` 为 `outbox_event` 增加 `locked_until` / `lock_owner` 与抢占索引 `idx_outbox_claim (status, next_retry_at, locked_until)`，支撑 relay 两阶段租约抢占；`global.outbox_event` 仍在 `global` 未分片 keyspace，`vschema.json` 中该表路由无需变更。
4. 修改服务配置：DSN 的 database 段按服务指向对应 keyspace，`auto_migrate: false`：
   - `player_sharded`：`player`、`battle`、`inventory`、`mail`、`wallet`、`shop`、`reconcile`；
   - `global`：`account`、`config`、`payment`、`rank`；
   - 跨 keyspace：`mail`、`admin` 同时使用两个 DSN（`mysql.dsn` 指向 `player_sharded`，`mysql.global_dsn` 指向 `global`），`reconcile` 需要 `global`（支付订单）与 `player_sharded` 对账数据。

   阶段一新增表路由：`player_sharded` 包含 `stage_reward_claim`、`tower_upgrade_ledger`、`item_use_ledger`、`diamond_account`、`diamond_ledger`、`shop_order`、`shop_purchase_limit`；`global` 包含 `stage_meta`、`tower_level_config`、`shop_product`、`item_config`（`vschema.json` 已更新）。
   阶段二批次 2 新增表路由：`player_sharded` 包含 `player_signin`、`player_quest_progress`、`player_guide`、`player_event_ledger`（均以 `player_id` 为分片键）；`global` 包含 `signin_config`、`quest_config`、`achievement_config`、`guide_config`。
   阶段二批次 3 新增表路由：`player_sharded` 包含 `global_mail_claim`（主键 `player_id, global_mail_id`）；`global` 包含 `global_mail`、`announcement`。`mail` 服务同时使用两类 keyspace：`mysql.dsn` 指向 `player_sharded`，`mysql.global_dsn` 指向 `global`；未配置 `global_dsn` 时回退复用 `dsn`（本地单库）。全服邮件领取状态清理任务先查 `global.global_mail` 过期 ID，再按 `global_mail_id IN (...)` 删除 `global_mail_claim`；该 DELETE 无 `player_id` 会广播全部分片，属于低频后台批处理（每批 500 个 ID），启用 `retention.global_mail_claim_days` 前请评估分片数。
   阶段二批次 4 新增表路由：`global` 包含 `rank_season`、`rank_season_reward`、`rank_season_snapshot`；`rank` 服务只访问 `global` keyspace（`mysql.dsn` 指向 `global`），排行榜实时榜仍在 Redis。
   阶段三批次 A 新增/变更：`global.account` 增加 `mute_until`（0 未禁言，Unix 秒）；`global` 新增 `admin_audit_log`（只追加，按 `action`、`(target_type, target_id)`、`created_at` 索引）。`admin` 服务的玩家总览以 `mysql.dsn`（`player_sharded`）按 `player_id` 读玩家/进度/背包/邮件/订单/风控，以 `mysql.global_dsn` 读 `account`/`payment_order` 并写 `admin_audit_log`；分片部署下两个 DSN 均应配置（未配置 `global_dsn` 时回退复用 `dsn`，仅适用于单库）。
   阶段三批次 B 新增/变更：`global.admin_audit_log` 增加 `operator_id`/`approval_id`；`global` 新增 `payment_refund`、`admin_user`、`admin_role`、`admin_user_role`、`admin_role_permission`、`admin_session`、`admin_approval`、`config_version`、`config_release`（配置发布/回滚版本与流水平台级热刷新信号）；`player_sharded` 新增 `shop_refund`（主键 `refund_id`，唯一键 `(order_id)`、`(biz_id)`，按 `player_id` 分片读取）。`admin` 服务不新增 keyspace，仍以双 DSN 访问（`player_sharded` 读 `shop_refund` 与总览，`global` 读写 RBAC/审批/充值退款/配置版本/审计）；`config` 服务在 `global` 读写 `config_version`/`config_release`（并继续使用 `stage_config_version`）。

   ```yaml
   # 以玩家维度服务为例
   mysql:
     dsn: "ngame:ngame@tcp(vtgate.ngame.svc:15306)/player_sharded?charset=utf8mb4&parseTime=True&loc=Local"
     read_dsn: "ngame:ngame@tcp(vtgate-read.ngame.svc:15306)/player_sharded?charset=utf8mb4&parseTime=True&loc=Local"
     auto_migrate: false
   ```
   `battle` 同时需要写 `global.outbox_event`：其默认库为 `player_sharded`，通过
   `mysql.outbox_table: "global.outbox_event"`（或环境变量 `MYSQL_OUTBOX_TABLE=global.outbox_event`）
   生成限定表名 SQL，GORM 会按 `` `global`.`outbox_event` `` 路由到未分片 keyspace。
   除 `mail`（`global_mail`/`announcement` + `mail`/`player_mail`/`global_mail_claim`）与 `admin`
   （总览读 `player_sharded`，账号/支付订单/审计读 `global`）同时使用两个 keyspace 外，其他服务只访问单一 keyspace，无需额外配置。

   所有玩家维度查询都已带 `player_id`/`id` 条件（邮件查询、幂等发件、唯一约束均已按玩家维度调整），
   VTGate 可直接路由到单分片。
5. 灰度验证：先在单 Region 将读流量切到 VTGate，再切写；保留原 MySQL 作为回滚路径，
   切换前用 `vtctldclient VDiff`/对账脚本校验 `gold_account`/`gold_ledger` 一致性。

## Schema 单一真源与 drift 检查

- **线上 schema 唯一真源**：`deploy/sql/schema/global.sql`、`deploy/sql/schema/player_sharded.sql` 与 `deploy/sql/migrations/*.sql`；服务启动默认不执行 DDL，仅 `mysql.auto_migrate: true`（本地/单测）才运行 GORM AutoMigrate。
- **CI drift 门禁**：`go test ./pkg/schemadrift -count=1` 静态解析 schema SQL 与 `internal/*/model`、`pkg/outbox` 的 GORM 定义，双向比对列集合，任何一侧漏改都会失败。
- **新增/修改表检查清单**：
  1. 更新对应服务的 `model`（`TableName()` 与 `gorm:"column:..."` 列定义）；
  2. 更新 `deploy/sql/schema/*.sql` 的建表/列定义；
  3. 新增 `deploy/sql/migrations/00NN_*.sql`（只增字段/索引，不改已发布列语义）；
  4. 分片/跨 keyspace 表同步 `deploy/vitess/vschema.json`，并按需在 `deploy/vitess/README.md` 记录路由；
  5. 运行 `go test ./pkg/schemadrift -count=1` 确认通过。

## 查询约束与注意事项

- **所有分片表业务查询必须带 `player_id` 条件**；`battle_record`、`risk_event` 的管理端全表查询会 scatter 到所有分片，仅限低频后台接口。
- **金币/钻石账本**：`gold_ledger` / `diamond_ledger` 均仅保留 `(player_id, biz_type, biz_id)` 唯一索引；清理任务默认关闭，
  开启 `retention.ledger_days` 前必须归档并确保保留窗口大于业务幂等窗口。
- **商店**：`shop_order` 唯一键 `(player_id, biz_id)`、`shop_purchase_limit` 主键 `(player_id, product_id, period_key)` 均以 `player_id` 为第一列；订单按 `(player_id, order_id)` 查询路由单分片，不用跨分片 lookup vindex。
- **邮件**：`mail` 表已增加 `player_id` 并作为幂等唯一键 `(player_id, biz_id)` 的第一列；
  `player_mail` 唯一键为 `(player_id, mail_id)`，与分片键一致。
- **留存**：`player_signin`、`player_quest_progress`、`player_guide`、`player_event_ledger` 所有查询均带 `player_id`，主键均以 `player_id` 为第一列，可单分片路由。
- **全服邮件与公告**：`global_mail`/`announcement` 位于 `global` 未分片 keyspace，按主键/状态查询；`global_mail_claim` 位于 `player_sharded`，按 `(player_id, global_mail_id)` 主键单分片读写，不跨分片查询。
- **赛季排行榜**：`rank_season`、`rank_season_reward`、`rank_season_snapshot` 均位于 `global` 未分片 keyspace，分别按赛季 ID、`(season_id, player_id)` 唯一键与 `(season_id, board, board_key, board_rank)` 唯一键查询；结算扫描只命中到期且未结算的少量赛季。
- **GM 后台与审计**：`admin_audit_log`、`admin_user`/`admin_role`/`admin_user_role`/`admin_role_permission`、`admin_session`、`admin_approval`、`payment_refund`、`config_version`、`config_release` 位于 `global` 未分片 keyspace；`shop_refund` 位于 `player_sharded`（按 `player_id` 分片，订单号/退款单查询均带 `player_id` 或在管理端分类型查询）。玩家总览的所有 `player_sharded` 查询均带 `player_id` 条件（`player.id` 按 `id`），每条列表独立 `LIMIT`，不会跨分片聚合大结果集。`admin` 会话仅保存 token 的 SHA-256 哈希；审批单保存冻结 `payload_json` 与 `payload_hash`，批准执行仅使用冻结参数。
- **自增主键**：`reward_ledger`、`inventory_ledger`、`gold_ledger`、`mail`、`player_mail` 仍使用自增 ID，
  在 Vitess sharded keyspace 中需要配置 sequence（或由后续改造改用雪花 ID）。若未配置 sequence，
  上线前应切换为应用层 ID。
- **跨分片排序/分页**：排行榜已走 Redis；后台风险事件/战斗记录查询按 `player_id` 或时间+类型索引，
  避免在高频接口上做跨分片 JOIN。
- **lookup vindex**：当前所有按业务键查询（订单号等）已放在 `global` keyspace，不需要 lookup vindex；
  若后续把订单迁入分片 keyspace，可按 Vitess 文档为 `order_id` 增加 `consistent_lookup_unique`
  vindex（backing table 放在独立未分片 keyspace）。
