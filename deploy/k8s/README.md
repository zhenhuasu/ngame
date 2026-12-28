# Kubernetes 部署说明

## 前置条件

集群内需已提供以下中间件 Service（可通过 Operator、托管服务或独立的 helm chart 部署）：

| Service | 端口 | 要求 |
|---|---|---|
| `mysql` | 3306 | 库 `ngame`，账号 `ngame/ngame`（或通过 Secret 覆盖 DSN） |
| `redis` | 6379 | 可无密码，或通过 `REDIS_PASSWORD` 注入；用于缓存、战斗态、排行榜、分布式限流、在线心跳与人数快照 |
| `etcd` | 2379 | v3 API |
| `nats` | 4222 | 开启 JetStream（`-js`），Stream `GAME` 由服务连接时自动创建（默认驱动，保留兼容） |
| `kafka`（阶段二） | 9092 | 生产默认消息驱动，Topic 需 3 副本 + `min.insync.replicas=2`；示例见 `optional/kafka-topics.yaml` |
| `clickhouse`（阶段二） | 9000/8123 | 分析库，`analytics` 消费事件批量写入；初始化 SQL 见 `deploy/clickhouse/init.sql` |
| `vitess`（阶段三） | 15306 | 可选替代 `mysql` Service，接入说明见 `deploy/vitess/README.md` |
| `tempo`（可选） | 4317 | 仅开启 `TRACING_ENABLED=true` 时需要，接收 OTLP gRPC |

监控栈需提供 Prometheus（抓取 Pod 注解或 ServiceMonitor）与 Grafana；Tempo 可复用集群已有实例，或将 `TRACING_ENABLED` 置为 `false`。

## 构建镜像

```bash
for s in gateway account player config battle rank presence inventory mail payment shop wallet analytics reconcile admin; do
  docker build -f deploy/docker/Dockerfile --build-arg SERVICE=$s -t ngame/$s:latest .
done
```

## 应用清单

```bash
make k8s-apply
# 或
kubectl apply -f deploy/k8s/
```

`kubectl apply -f deploy/k8s/` 为非递归，不会应用 `optional/` 下的 CRD 清单。

清单包含：

- `namespace.yaml`：命名空间 `ngame`
- `configmap.yaml`：非敏感环境变量（etcd/redis/nats/kafka/clickhouse 地址、`MQ_DRIVER`、`TRACING_ENABLED`、`OTLP_ENDPOINT`、`BATTLE_VERIFY_MODE` 等）
- `secret.yaml`：DSN、JWT 密钥、`ADMIN_TOKEN`、`PAYMENT_MOCK_SECRET`、`ADMIN_BOOTSTRAP_USERNAME`/`ADMIN_BOOTSTRAP_PASSWORD`（生产请替换为 SealedSecrets/ExternalSecrets）
- `deployments.yaml`：各服务的 Deployment（含 wallet 金币/钻石强一致账本、shop 虚拟商店与订单补偿、analytics 分析消费、presence 在线统计与 admin GM 后台/审计）（含就绪/存活探针、资源限制、metrics 端口与 Prometheus 抓取注解）
- `services.yaml`：各服务 ClusterIP Service（同时暴露业务端口与名为 `metrics` 的指标端口），gateway 以 NodePort 30080 暴露
- `hpa.yaml`：gateway、battle、presence、inventory、mail、payment、shop、analytics 的 HPA（依赖 metrics-server）
- `poddisruptionbudgets.yaml`：gateway/wallet/battle/presence/payment/shop/analytics 的 PDB，保证节点维护时至少 1 个副本可用
- `optional/servicemonitor.yaml`：可选的 Prometheus Operator `ServiceMonitor`，按 `port: metrics` 抓取全部 ngame Service
- `optional/kafka-topics.yaml`：Strimzi `KafkaTopic` 声明示例（含 `topicName`、分区/副本/ISR 配置）
- `optional/reconcile-cronjob.yaml`：只读对账 CronJob 示例（每 5 分钟 `-once` 执行，只告警不修复）
- `presence` 生产配置默认 `default_region: "${REGION:-region1}"`，多 Region 部署时按 Region 注入 `REGION` 并连接本 Region Redis Cluster

### 可选 ServiceMonitor

若集群使用 Prometheus Operator 且已安装 `monitoring.coreos.com/v1` CRD：

```bash
# 按集群实际的 Prometheus serviceMonitorSelector 调整 metadata.labels（如 release 标签）
kubectl apply -f deploy/k8s/optional/servicemonitor.yaml
```

若未安装 CRD，直接依赖 Pod 上的注解抓取：

```yaml
prometheus.io/scrape: "true"
prometheus.io/port: "<920x>"
prometheus.io/path: "/metrics"
```

## 配置要点

| 环境变量 | 默认（configmap/secret） | 说明 |
|---|---|---|
| `TRACING_ENABLED` | `true` | 为 `false` 时关闭 OTLP 导出，业务照常运行 |
| `OTLP_ENDPOINT` | `tempo:4317` | OTLP gRPC 地址 |
| `BATTLE_VERIFY_MODE` | `full` | `full / sample / rule`；运行时可通过 Redis `cfg:battle:verify` 热覆盖 |
| `ADMIN_TOKEN` | `change-me-admin-token` | 静态管理端 `X-Admin-Token`（break-glass 超管，审计 `operator=admin_token, operator_id=0`）；留空则仅在 admin 会话可用时注册管理路由 |
| `ADMIN_BOOTSTRAP_USERNAME` / `ADMIN_BOOTSTRAP_PASSWORD` | 空（需注入） | 阶段三批次 B 首个 `super_admin` 初始账号，仅首次启动且账号不存在时创建；生产不提供默认值，未配置则跳过自动创建。本地 compose 默认 `admin/admin123456`，上线后应立即修改密码或首次登录后重置 |
| `PAYMENT_MOCK_SECRET` | `change-me-in-production` | Mock 支付渠道 HMAC 验签密钥 |
| `REDIS_ADDR` | `redis:6379` | gateway 分布式限流与各服务缓存使用 |
| `MQ_DRIVER` | `kafka` | 生产消息驱动，可临时切回 `nats` 回滚 |
| `KAFKA_BROKER` | `kafka:9092` | Kafka broker 地址 |
| `CLICKHOUSE_ENABLED` | `true` | 关闭后 analytics 只确认事件不写分析库 |
| `CLICKHOUSE_ADDR_1` | `clickhouse:9000` | ClickHouse 原生协议地址 |
| `MYSQL_GLOBAL_DSN` | 空 | Vitess 分片部署下跨 keyspace 服务的附加 DSN：`mail` 同时访问 `player_sharded`（`mysql.dsn`）与 `global`（`global_mail`/`announcement`）；`admin` 以 `mysql.dsn` 读玩家分片库（玩家/进度/背包/邮件/订单/风控总览），以 `global_dsn` 读账号/充值订单并写 `admin_audit_log`；`reconcile` 用于访问 `payment_order` 所在 `global`。为空时复用 `MYSQL_DSN`（本地/单库部署） |

> Vitess 分片部署注意：`mail` 与 `admin` 的 `MYSQL_DSN` 指向 `player_sharded`、`MYSQL_GLOBAL_DSN` 指向 `global`；
> `rank` 只访问 `global`，其 `MYSQL_DSN` 直接指向 `global`。完整表路由见 `deploy/vitess/README.md`。
>
> 存量库升级到阶段三批次 B 需先执行 `deploy/sql/migrations/0009_phase3_admin_b.sql`（global 与 player_sharded 两个 keyspace），
> 再滚动发布 `admin`/`config`/`shop`/`payment`/`gateway`；`admin` 启动时会幂等初始化内置角色并按 `ADMIN_BOOTSTRAP_*` 创建首个超管。
> `config` 服务通过轮询 `config_release` 最大 ID 实现多副本热刷新（默认 2s），发布/回滚后所有副本在数秒内生效。

多副本雪花 ID：`pkg/idgen.NodeFromHost` 在 K8s 环境下根据 Pod 主机名哈希得到 `[0,1023]` 节点号；也可通过 `SNOWFLAKE_NODE` 显式指定。所有 Deployment 默认 2 副本，避免同毫秒 ID 冲突。

## 访问

```bash
# 通过 NodePort 访问网关
curl http://<node-ip>:30080/healthz

# 管理端风控事件查询（需正确 ADMIN_TOKEN）
curl -H "X-Admin-Token: <token>" "http://<node-ip>:30080/api/v1/admin/risk-events?limit=20"

# GM 玩家总览与审计查询（admin 服务需已部署，gateway 通过 gRPC 访问 admin:9113）
curl -H "X-Admin-Token: <token>" "http://<node-ip>:30080/api/v1/admin/players/1001?limit=20"
curl -H "X-Admin-Token: <token>" "http://<node-ip>:30080/api/v1/admin/audit-logs?action=grant_reward&limit=20"

# 阶段三批次 B：管理员登录获取会话 token（仅存 SHA-256 哈希），后续用 Authorization: Bearer <token>
curl -X POST "http://<node-ip>:30080/api/v1/admin/login" \
  -H "Content-Type: application/json" -d '{"username":"<admin>","password":"<password>"}'
curl -H "Authorization: Bearer <session-token>" "http://<node-ip>:30080/api/v1/admin/me"
# 兼容静态 X-Admin-Token（break-glass）：存在该请求头时只按静态 token 校验，无效直接 401
curl -H "X-Admin-Token: <token>" "http://<node-ip>:30080/api/v1/admin/approvals?status=pending"
```

生产环境建议在 gateway 前增加 Ingress + TLS，并将 gateway Service 改为 ClusterIP。
