# ngame

塔防游戏后端基础架构：Go 微服务 + 短链接客户端 + 客户端模拟/服务端重放校验，内置可观测性、分布式限流/熔断、战斗风控与背包/邮件/支付服务。

## 技术栈

- 接入：gin（短链接 HTTP）
- 服务间：gRPC + protobuf + etcd 服务发现
- 存储：MySQL（gorm + dbresolver 读写分离）+ Redis（UniversalClient，支持单实例/Sentinel/Cluster）
- 异步：本地默认 NATS JetStream；生产可配置切换 Kafka（`pkg/broker` 统一抽象，acks=all + 按 player_id 分区）
- 分析：ClickHouse 异步批量写入（战斗记录/风控事件，`analytics` 服务消费事件）
- 战斗引擎：独立纯 Go module `engine/`，客户端与服务端共用，确定性可重放
- 可观测性：Prometheus 指标 + OpenTelemetry 链路追踪（OTLP → Tempo）+ Grafana，日志携带 `trace_id` / `request_id`
- 稳定性：混合限流（普通接口本地令牌桶、登录/支付 Redis 滑动窗口）+ `sony/gobreaker` gRPC 熔断 + 本地消息表 outbox + 两级缓存
- 风控：`full / sample / rule` 三档校验 + Redis 动态热切换 + `risk_event` 留痕与 `risk.event` 事件
- 支付：可插拔 `Channel` 接口 + Mock 渠道（HMAC-SHA256 验签）
- 高并发架构：多币种（金币/钻石/体力）强一致账本 wallet、阶段一可玩闭环（章节关卡/解锁/进度与奖励、防御塔局外升级与 effective config、虚拟商店 shop 与订单补偿、道具使用）、邮件领取状态机、幂等流水、配置版本快照、多 Region 预留（JWT Region）、Vitess 分片兼容 schema、大表分批清理、只读一致性对账、在线人数统计与 Prometheus 告警，详见 `doc/high-scale-architecture.md`
- 阶段三批次 C：账号登录失败锁定与管理员解锁、客户端版本强更（`client_version` 配置 + 网关中间件 + `42600`）、功能开关（`feature_flag` 配置 + Region/白名单/百分比灰度 + 本地/Redis 短缓存）
- 阶段三批次 D：社交服务 `social`（独立 gRPC 9112 / metrics 9214）：好友与黑名单、体力互赠（wallet 第三币种 `stamina`）、公会与每日捐献、助战解析（配置化助战白名单/等级上限/每日次数）、聊天短轮询与敏感词/禁言/举报治理、公会/世界 Boss（服务端校验战斗结果累计伤害、Redis Lua 同步 HP/排行、分布式锁幂等结算）；网关功能开关 `social.friend/guild/chat/assist/boss` 与 `/api/v1/friends|guilds|chat|bosses|admin/social` 路由，非核心链路异常降级
- 阶段三 5.2：异步竞技场服务 `arena`（独立 gRPC 9114 / metrics 9216）：真实阵容攻防（引擎 `ModeArena`/`ActionDeploy`，进攻方军费部署兵种与技能、防守塔自动攻击并被摧毁、超时守方胜）、防守阵容版本化快照（塔等级以 inventory 真实库存为准）、有效配置锁定进 battle 并强制完整重放、`arena.challenge_settled` 异步幂等结算积分/战报/排行、赛季设置默认积分（胜 +20 / 负 -10 保底 0、防守成功 +5 每日上限 50）与赛季结算发奖、异常胜率/短时击破风控；网关 `arena.pvp` 功能开关与 `/api/v1/arena/*`、管理端 `/api/v1/admin/arena/seasons*`（`ops:read/ops:write` 与二次鉴权/审计）
- 架构优化（批次 1、2 已落地，详见 `doc/optimization-plan.md`）：outbox 两阶段 relay 与 `auto_migrate` 默认关闭；后台任务统一生命周期、优雅退出与 metrics 端口 `/readyz`；gateway proto 响应 descriptor 直接编码；竞技场排名 SQL/复合索引优化并移除只写不读的 Redis ZSet；Redis/MySQL 连接池与 RPC 超时分级可配；`mysql.Primary` 强一致读规范；`pkg/metrics` 按域拆分；arena/social Redis store 下沉；`internal/testkit`、benchmark 与 buf/CI 门禁
- 可复用基础库：`pkg/`（app/config/log/mysql/redis/natsx/kafka/broker/clickhouse/grpcx/httpx/registry/lock/idgen/auth/errcode/metrics/tracing/ratelimit/circuitbreaker/risk/event/cache/outbox/maintenance）

## 服务与端口

| 服务 | 职责 | 业务端口 | metrics |
|---|---|---|---|
| gateway | HTTP 入口、JWT 鉴权、限流、熔断、协议转换、客户端版本强更校验与功能开关评估 | HTTP 8080 | 9200 |
| account | 游客/账号登录注册、JWT 签发、登录失败锁定与管理员解锁 | gRPC 9101 | 9201 |
| admin | GM 后台：玩家总览（跨库只读）、幂等发奖/发邮件、账号控制（含解锁登录）、RBAC 登录与角色管理、双人审批流、商店/充值订单关单退款、配置发布/回滚、审计落库/查询/CSV 导出 | gRPC 9113 | 9215 |
| player | 玩家资料、奖励、关卡进度/解锁校验、首通与星级奖励领取（货币入 wallet） | gRPC 9102 | 9202 |
| config | 关卡/塔/怪/波次配置、关卡目录与奖励元数据、塔升级/商品/道具/助战（`assist_config`）配置下发、客户端版本与功能开关配置，版本发布/回滚与多副本热刷新 | gRPC 9103 | 9203 |
| battle | 开局解锁校验、助战塔快照解析与 Boss 挑战上下文、effective config 下发、竞技场锁定配置开局（`StartArena`）与强制完整重放、结算校验（重放/抽样/规则）、风控事件 | gRPC 9104 | 9204 |
| rank | 排行榜（赛季关卡/总星级/模式榜 ZSet、异常分数风控、到期结算发奖与历史快照） | gRPC 9105 | 9205 |
| presence | 在线心跳、全服/Region 在线人数与峰值统计（Redis 分片 ZSET） | gRPC 9110 | 9212 |
| inventory | 背包道具使用、防御塔解锁与局外升级（Redis 缓存、幂等流水） | gRPC 9106 | 9206 |
| mail | 邮件列表/已读/领取状态机、消费支付事件发附赠道具邮件 | gRPC 9107 | 9207 |
| payment | 充值订单、渠道回调验签与幂等、金币直充 wallet；管理端关单（Mock 渠道支持）与审核后整单退款（先扣回金币再退渠道） | gRPC 9108 | 9208 |
| shop | 虚拟商店：商品配置化、金币/钻石扣款、限购、订单状态机与后台补偿；管理端关单（归还限购）与整单退款（不回收已发奖励只记录成本） | gRPC 9111 | 9213 |
| social | 社交：好友/黑名单、体力互赠、公会与捐献、助战解析、聊天短轮询与治理、公会/世界 Boss 挑战与结算；非核心链路降级 | gRPC 9112 | 9214 |
| arena | 异步竞技场：真实阵容攻防、防守阵容版本化快照、每日次数、赛季积分/排行/战报、赛季结算发奖与风控 | gRPC 9114 | 9216 |
| wallet | 金币/钻石/体力多币种强一致账本（幂等入账/扣减/余额查询） | gRPC 9109 | 9209 |
| analytics | 消费战斗记录/风控事件，批量写入 ClickHouse | 无 | 9210 |
| reconcile | 只读数据一致性对账（金币/钻石/体力余额与流水、支付/邮件金币、商店已发货未扣款），可 `-once` 或常驻 | 无 | 9211 |

## 目录

```
api/             protobuf 定义与生成代码
cmd/             各服务入口 + smoke 冒烟客户端
engine/          确定性塔防引擎（独立 go module，双端共用）
internal/        各服务业务实现（gateway/account/admin/player/config/battle/rank/presence/inventory/mail/payment/shop/wallet/social/arena）
cmd/analytics     分析链路消费服务（ClickHouse 批量写入）
cmd/presence     在线心跳与在线人数统计服务
cmd/shop         虚拟商店服务（商品/限购/订单状态机/补偿）
cmd/admin        GM 管理后台服务（跨库总览、发奖/发邮件、账号控制与解锁登录、审批/退款/配置编排、审计落库）
cmd/social       社交服务（好友/体力互赠/公会/助战/聊天短轮询/Boss 与治理）
cmd/arena        异步竞技场服务（真实阵容攻防/防守快照/赛季积分排行/赛季结算发奖）
cmd/reconcile     只读对账任务（金币/钻石/体力余额、支付/邮件金币、商店发货，支持 CronJob -once）
pkg/             基础库
configs/         local / prod 配置
deploy/          docker-compose、Dockerfile、k8s manifests、observability 配置、SQL
doc/             架构、战斗、数据模型、路线图及 M4 专项文档
```

## 快速开始

### 1. 启动中间件

```bash
# 方式 A：已有本地 redis / etcd 时，只起 mysql + nats
docker compose -f deploy/docker-compose.yml up -d mysql nats

# 方式 B：全量中间件（mysql/redis/etcd/nats）
make up-middleware
```

### 2. 启动服务

> `mysql.auto_migrate` 未配置时默认 `false`（启动不执行任何 DDL）；`configs/local/*.yaml` 显式开启 `true` 便于本地首次启动自动建表，`configs/prod/*.yaml` 显式关闭。
> 线上/pre 环境的 schema 唯一真源是 `deploy/sql/schema/*.sql`（存量升级按序执行 `deploy/sql/migrations/*.sql`），model 与 schema 的列漂移由 `pkg/schemadrift` 单测拦截。
> 连接池与超时均为可选配置（0/缺省回落默认值）：Redis 支持 `redis.pool_size`、`min_idle_conns`、`dial_timeout_ms`、`read_timeout_ms`、`write_timeout_ms`；下游 gRPC 支持 `rpc.default_timeout_ms`、`fast_timeout_ms`、`normal_timeout_ms`、`heavy_timeout_ms` 与按完整方法名覆盖的 `rpc.method_timeouts_ms`（默认 5s/1s/3s/5s）；MySQL 支持 `conn_max_idle_time_seconds` 等连接池项。强一致读使用 `mysql.Primary`；超时预算、后台任务指标与 metrics 端口 `/readyz` 说明见 `doc/optimization-plan.md` 与 `doc/observability.md`。

每条命令一个终端（本地依赖默认指向 127.0.0.1）：

```bash
make run-config
make run-account
make run-player
make run-inventory
make run-battle
make run-rank
make run-presence
make run-wallet
make run-payment
make run-mail
make run-shop
make run-admin
make run-social
make run-arena
make run-analytics
make run-gateway
# 可选：只读对账（-once 单次执行）
go run ./cmd/reconcile -config configs/local/reconcile.yaml -once
```

或一次性容器化启动（含业务服务）：

```bash
make up             # compose 全量业务栈
```

> 顺序建议：config / account / inventory / wallet 先起，player / battle / rank / presence / payment / mail / shop / admin / social / arena 后起，最后 gateway。gRPC 为懒连接，但服务首次处理请求前应完成 etcd 注册；arena 额外依赖 config、inventory、battle、player、wallet、admin，并消费 battle 发布的 `arena.challenge_settled`。

阶段二可选中间件（Kafka + ClickHouse，本地默认不启用）：

```bash
make phase2-up    # 启动 docker compose phase2 profile 的 kafka / clickhouse
# 服务使用 Kafka：启动服务时设置 MQ_DRIVER=kafka（host 运行默认 KAFKA_BROKER=127.0.0.1:9092）
MQ_DRIVER=kafka make run-battle
# 启用 analytics 写入 ClickHouse：CLICKHOUSE_ENABLED=true CLICKHOUSE_ADDR=127.0.0.1:9000 make run-analytics
```

### 3. 启动可观测性栈（可选）

```bash
# 启动完整业务 + Prometheus / Tempo / Grafana
make obs-up

# 若需要业务服务向 Tempo 上报链路
TRACING_ENABLED=true make obs-up
```

本地二进制运行服务时也可单独启动监控栈：

```bash
docker compose -f deploy/docker-compose.yml --profile observability up -d tempo prometheus grafana
```

访问入口：Grafana <http://127.0.0.1:3000>、Prometheus <http://127.0.0.1:9090>、Tempo <http://127.0.0.1:3200>。本地二进制运行时 Prometheus 抓取目标需调整为宿主机地址，详见 `doc/observability.md`。

停止全部：`make obs-down`（等价 `make down`，会一并停止 observability profile 服务）。

### 4. 冒烟验证

```bash
make smoke    # 或 go run ./cmd/smoke -gateway http://127.0.0.1:8080
```

冒烟依次验证：

1. 游客登录 → 玩家资料 → 开局 → 本地引擎模拟 → 结算重放通过；
2. NATS 异步发奖与排行榜更新；
3. 篡改结果被拒绝，并生成 `result_mismatch` 风控事件；
4. 管理端 `GET /api/v1/admin/risk-events`（带 `X-Admin-Token`）能查到该事件；
5. 创建充值订单 → Mock 支付 → `/wallet/balance` 金币直充到账 → 重复支付幂等（保持 `delivered` 且金币不重复入账）；
6. 等待 `payment.succeeded` 消费生成「充值到账」邮件（仅附赠道具）→ 领取邮件 → 背包道具到账、钱包余额不变、重复领取被拒、防御塔接口可用；
7. 阶段一可玩闭环：`GET /api/v1/stages` 目录与解锁状态（新玩家仅第 1 关解锁）→ 进度查询 → 未解锁关卡开局被拒 → 首通/3 星奖励领取与幂等 → 第 1 关进度达标后解锁第 2 关 → 防御塔解锁/升级并校验 effective config（伤害 50→60）重放通过 → 商店购买（金币/钻石）、每日限购拒绝、订单查询、重复 `biz_id` 幂等 → 道具使用与幂等 → 新玩家金币不足升级被拒；
8. 阶段二留存（步骤 31-34）：新账号签到/重复签到幂等、通关触发异步任务与成就进度并可领、新手引导顺序推进与跳步拒绝；
9. 阶段二运营与账号（步骤 35-37）：管理端创建全服邮件与公告并记录审计 → 玩家邮件列表按 Region 合并展示 → 领取奖励入账且重复领取被拒 → 公告按渠道过滤；游客绑定保留 `player_id`、登出后旧 token 立即失效、新密码登录可用；昵称/头像校验、冷却期内改昵称被拒、仅改头像允许且资料刷新；
10. 阶段二排行榜赛季（步骤 38）：管理端创建短赛季（非法奖励区间被拒）→ 挑战模式通关写入赛季关卡/总星级/模式榜并返回自身排名 → 到期后台结算发奖与快照落库 → 重复结算幂等且不重复入账 → 历史快照分页与模式榜快照查询；
11. 阶段三批次 A GM 后台与审计（步骤 39-42）：管理端玩家总览聚合账号/资料/资产/背包/邮件/风控；发奖与发邮件强制 `biz_id` 且重复提交幂等；封禁/解封使旧 token 失效、踢下线后需重新登录、禁言/解除落库；审计日志记录成功/失败操作并脱敏，支持游标分页；既有全服邮件创建等管理端写操作同步落审计表。
12. 阶段三批次 B（单测覆盖，暂未纳入 `cmd/smoke`）：管理员会话登录/登出/RBAC 角色权限与最后超管保护；审批单冻结参数、不可自批、并发条件更新与失败可重试；商店/充值订单关单与整单退款（幂等、Mock 渠道关单退款、其他渠道 fail-closed、充值退款钱包不足拒绝且不产生负余额）；配置发布/回滚（复制旧版本为新版本、乐观锁 `expected_version`、多副本热刷新、`EnsureVersionBaseline` 回填 v1）与审计 CSV 导出（公式注入转义）。
13. 阶段三批次 C（单测覆盖，暂未纳入 `cmd/smoke`）：账号连续登录失败触发 Redis 锁定（未注册用户名同样计数、锁定期正确密码也拒绝、成功登录清零、Redis 故障默认 fail-open 可配置 fail-close）与管理员解锁/审计；`client_version`/`feature_flag` 配置校验、发布、回滚与内存加载；网关版本强更中间件（缺失版本头默认放行、`strict_header` 灰度、低版本 426/42600、豁免路径、配置故障用旧缓存或 fail-open）与功能开关 Region/白名单/确定性百分比判定及缓存降级。
14. 阶段三批次 D 社交（步骤 43-49）：经管理员审批发布 `social.*` 功能开关与 `assist_config` → 好友申请/接受/体力赠礼每日幂等与体力钱包到账 → 公会创建/加入/角色/捐献幂等/公会频道/审批流/解散 → 聊天短轮询 `since_id`、敏感词拒绝、举报处理删除、管理端系统消息与治理审计 → 助战开局携带 `assist_player_id` → 管理端创建世界 Boss、玩家挑战开局、`battle.settled` 服务端计算伤害累计并同步 HP/排行、到期自动结算发放体力奖励（7+11=18）、重复结算幂等与审计 → 拉黑/解除及赠礼拒绝。
15. 阶段三 5.2 异步竞技场（步骤 50-54）：管理员审批发布 `arena.pvp` 功能开关并等待网关生效 → 双方解锁防御塔并保存防守阵容（伪造塔等级被库存真实等级覆盖）→ 管理端创建/下架/重新启用/查询赛季（默认积分胜 +20、负 -10、防守 +5 每日上限 50）→ 按积分获取对手列表 → 开始挑战（扣每日次数）→ 客户端 `engine.Run` 模拟真实阵容攻防（部署兵种、技能、拆塔、攻击基地）→ 上报 `/api/v1/battle/settle`（服务端强制完整重放）→ 等待 `arena.challenge_settled` 异步更新积分（1000→1020）、战报与排行（进攻方/防守方均可见）→ 篡改结果被拒且挑战收敛为 `failed`、积分不变 → 管理端结算到期赛季（重复结算幂等）并校验真实会话管理员审计记录。

## 战斗与业务闭环简述

1. `POST /api/v1/battle/start`：服务端校验配置、生成 `battle_id + seed`，下发关卡配置。
2. 客户端用 `engine.Run(seed, config, actions)` 本地模拟，实时渲染。
3. `POST /api/v1/battle/settle`：上报操作序列与声称结果；服务端按当前校验模式（`full` / `sample` / `rule`）重放比对或做规则不变量校验，失败则记录风控事件。
4. 校验通过后通过 outbox/broker 发布 `battle.settled`，player/rank 异步消费，Boss 挑战结算事件同时由 social 按服务端校验结果计算伤害并幂等累计；并发布 `battle.recorded` 供 analytics 写入 ClickHouse；校验失败则拒绝并留痕。
5. 竞技场：`POST /api/v1/arena/challenges` 由 arena 生成有效配置（赛季关卡配置 + 对手防守快照 + Arena 参数）并经 `battle.StartArena` 锁定；客户端同样用 `engine.Run` 模拟后经 `POST /api/v1/battle/settle` 上报，battle 强制完整重放，只发布 `arena.challenge_settled`（不发布普通 `battle.settled`）；arena 消费后更新挑战、战报、积分（胜 +20 / 负 -10 保底 0、防守 +5 每日上限 50）；排行榜与自身名次直接查询 `arena_player_rating`（不再维护 Redis ZSet），校验失败事件则把挑战收敛为 `failed`。
6. 充值：创建订单 → Mock 支付/渠道回调 → 发布 `payment.succeeded` → mail 消费发到账邮件 → 玩家领取后 player 加金币、inventory 加道具。

## 测试

```bash
make build
make test     # 含 engine 确定性单测、verify 规则单测、熔断/风控/支付渠道等单测
make vet
make proto           # 用固定版本 buf/插件重新生成 protobuf 代码（make tools 安装到 bin/）
make proto-breaking  # 校验 proto 只增不改（对比 origin/main）
make proto-check     # 校验 api/gen/go 生成物与 proto 源一致
make validate-configs # 校验 configs/ 与 deploy/ 下全部 YAML/JSON 语法

# schema 单一真源 drift 检查：model 列集合必须与 deploy/sql/schema/*.sql 完全一致
go test ./pkg/schemadrift -count=1

# 全量测试、竞态测试与 engine 独立 module 测试（CI 见 .github/workflows/ci.yml）
go test ./... -count=1
go test -race -count=1 ./pkg/app/... ./pkg/outbox/... ./pkg/grpcx/... ./pkg/redis/... ./pkg/mysql/... ./internal/gateway/... ./internal/arena/... ./internal/social/... ./internal/battle/...
cd engine && go test ./... -count=1

# 响应序列化 benchmark 基线（social / arena / admin fast vs legacy）
go test ./pkg/httpx -run '^$' -bench '^BenchmarkProtoToMap$' -benchmem
```

## 文档

- `doc/architecture.md`：总体架构、服务拆分、通信与部署
- `doc/battle.md`：客户端模拟 + 服务端校验协议与确定性约束
- `doc/data-model.md`：MySQL 表、Redis key、NATS 事件、gRPC 接口
- `doc/observability.md`：指标清单、`/readyz` 与后台任务健康、序列化性能基线、链路追踪埋点、Prometheus/Tempo/Grafana 与 K8s 监控
- `doc/stability.md`：两级限流、熔断状态机、异步容错与故障演练
- `doc/risk.md`：抽样降级模式、动态配置、规则校验与风控事件
- `doc/services.md`：inventory / mail / payment / shop / wallet / presence / account / admin / social / arena 接口、状态机、幂等、阶段一玩法扩展、GM 后台/审计、批次 C 账号安全/版本治理、批次 D 社交与 5.2 异步竞技场
- `doc/feature-roadmap.md`：阶段一可玩闭环（P0）实施与验收标记、后续阶段规划
- `doc/roadmap.md`：里程碑、阶段三/四已完成/未完成项与验收标准
- `doc/optimization-plan.md`：整体架构可靠性、性能、代码质量与可读性、代码包组织、重复代码合并的优化方案与分阶段验收（含批次 1、2 实施记录、benchmark/超时预算/连接池基线）
- `deploy/vitess/README.md`：Vitess 分片、vschema、SQL schema 与存量迁移说明
