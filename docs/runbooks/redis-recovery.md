# Runbook：Redis 降级与故障恢复

适用于本地 Compose（`deploy/compose`）和单节点 K3s（`deploy/k8s`）实验环境。演练记录见 [2026-12-20 Redis 降级与恢复演练](../reports/2026-12-20-redis-degradation.md)。

## 1. 设计边界与原则

按 [ADR 0002](../adr/0002-modular-monolith-mysql-rabbitmq.md) 约定，**Redis 不承载任何交易状态**，只承担两类丢失后可重建或可回退的辅助功能：

| 功能 | 入口 | 正常行为 | Redis 不可用时的降级行为 |
| --- | --- | --- | --- |
| 库存只读查询缓存 | `GET /api/v1/inventories/:sku` | 按 `rt:inv:stock:t<tenant_id>:<sku>` 做短 TTL（默认 `5s`）Cache-Aside 缓存 | 跳过缓存直连 MySQL，返回实时库存 |
| 认证接口分布式限流 | `POST /v1/auth/*`、`/api/v1/auth/*` | 多实例共享 Redis 固定 1 分钟窗口（30 次/分钟/IP） | 回退为单实例内存固定窗口限流（30 次/分钟/IP），不返回 500/503 |

以下核心链路**始终以 MySQL 事务为唯一事实源**，不经 Redis，Redis 故障期间完全不受影响：

- 下单与幂等键（`POST /api/v1/orders`）
- 库存预占、确认、释放、回补（`Reserve` / `Confirm` / `Release` / `Restock`）
- 支付创建、渠道回调、退款执行与超时关单
- 对账（`cmd/reconcile`）

## 2. 故障期间的系统表现

| 维度 | 表现 | 说明 |
| --- | --- | --- |
| 新实例启动 | **正常启动**（进入降级态） | `cache.Open` 首次探测失败不阻塞进程启动，日志打印 `redis circuit opened, entering degraded mode` |
| `/readyz` | HTTP **200**，`status="degraded"`，`checks.redis="degraded"` | Redis 注册为可选依赖，**不触发 K8s 摘流**，也不给业务响应加 `Connection: close` |
| 熔断与快速失败 | 连续失败 `failure_threshold`（默认 3）次打开熔断器 | 冷却期 `cooldown`（默认 10s）内所有操作立即返回 `ErrDegraded`（微秒级），防止网络黑洞拖慢请求 |
| 自动探测与恢复 | 冷却期满放行单次半开探测；`/readyz` 的 `Ping` 成功也会立刻关闭熔断器 | **无需重启 `server` 或 `worker`** 即可自动切回正常态 |
| Prometheus 告警 | `RTRedisDegraded`（`severity: warning`） | `rt_redis_available{component="server"} == 0` 持续 1 分钟触发；不触发灰度自动中止 |

### 关键配置参数

默认值见 [configs/config.example.yaml](../../configs/config.example.yaml)，均可由环境变量覆盖：

| 配置项 | 环境变量 | 默认值 | 作用 |
| --- | --- | --- | --- |
| `redis.dial_timeout` | `RT_REDIS_DIAL_TIMEOUT` | `500ms` | 建连超时，防止网络黑洞长期阻塞 |
| `redis.read_timeout` | `RT_REDIS_READ_TIMEOUT` | `200ms` | 单次读超时 |
| `redis.write_timeout` | `RT_REDIS_WRITE_TIMEOUT` | `200ms` | 单次写超时 |
| `redis.failure_threshold` | `RT_REDIS_FAILURE_THRESHOLD` | `3` | 连续失败达到该次数后打开熔断器（`redis.Nil` 缓存未命中不计入） |
| `redis.cooldown` | `RT_REDIS_COOLDOWN` | `10s` | 熔断快速失败窗口，到期后放行单次半开探测 |
| `redis.stock_cache_ttl` | `RT_REDIS_STOCK_CACHE_TTL` | `5s` | 库存只读查询缓存有效期；设为 `0s` 关闭缓存 |

> [!NOTE]
> `RT_REDIS_ADDR` 设为空字符串时会主动以 `disabled` 降级模式运行，适合故障排查或临时摘除 Redis。

## 3. 发现与诊断

### 3.1 检查应用状态与指标

```bash
# 查看 /readyz（Redis 故障时 HTTP 仍为 200，status="degraded"，checks.redis="degraded"）
curl -s http://127.0.0.1:8080/readyz

# 查看单实例 Redis 指标（server 指标端口默认 :9090）
curl -s http://127.0.0.1:9090/metrics | grep -E '^rt_redis_'
```

常用 PromQL（见 [docs/architecture/metrics.md](../architecture/metrics.md)）：

```promql
# 当前处于降级态的实例（0 = 降级，1 = 正常）
rt_redis_available == 0

# 近 5 分钟各功能降级回源速率（按原因区分 error / circuit_open）
sum by (feature, reason) (rate(rt_redis_fallback_total[5m]))

# 降级期间同步关注 MySQL 读压与连接池等待
go_sql_in_use_connections{db_name="mysql"}
rate(go_sql_wait_count_total{db_name="mysql"}[5m])
```

### 3.2 查看日志与 Redis 容器状态

应用进入和退出降级态会输出结构化日志：

- 进入降级：`level=WARN msg="redis circuit opened, entering degraded mode"`
- 半开失败：`level=WARN msg="redis half-open probe failed, keeping degraded mode"`
- 恢复正常：`level=INFO msg="redis circuit closed, recovered from degraded mode"`

检查 Redis 实例本身：

```bash
# Compose 环境
docker compose -f deploy/compose/docker-compose.yml ps redis
docker compose -f deploy/compose/docker-compose.yml logs --tail=100 redis

# K3s 环境
kubectl -n reliable-trade get pod redis-0 -o wide
kubectl -n reliable-trade describe pod redis-0
kubectl -n reliable-trade logs redis-0 --tail=100
```

## 4. 场景处置与恢复步骤

> [!IMPORTANT]
> 降级期间核心交易仍在正常进行，**不要因为 Redis 故障重启 `server` 或 `worker`，也不要执行应用回滚**。优先关注 MySQL 连接池与 CPU 使用率，同时修复 Redis 本身。

### 场景 A：Redis 进程崩溃或 Pod 异常退出

- **Compose**：
  ```bash
  docker compose -f deploy/compose/docker-compose.yml up -d --wait redis
  ```
- **K3s**：
  ```bash
  # StatefulSet 会自动拉起；若卡在 Terminating 或异常状态可重建 Pod
  kubectl -n reliable-trade delete pod redis-0
  kubectl -n reliable-trade rollout status statefulset/redis
  ```

### 场景 B：网络分区 / 防火墙丢包（黑洞）

1. 解除网络策略、安全组或宿主机防火墙阻断。
2. 确认网络恢复后，应用将在下一次 `/readyz` 探测或半开窗口自动恢复。
3. **过期缓存提示**：网络分区恢复（而非重启清空）时，分区前写入的旧库存缓存键最多在 `stock_cache_ttl`（默认 5 秒）内自然过期，不影响任何下单扣减正确性。若需立即清除所有旧缓存键，可执行：
   ```bash
   # Compose
   docker compose -f deploy/compose/docker-compose.yml exec redis redis-cli FLUSHDB
   # K3s
   kubectl -n reliable-trade exec redis-0 -- sh -ec 'redis-cli FLUSHDB'
   ```

### 场景 C：Redis 内存打满（OOM）或只读模式（READONLY）

症状：应用日志出现 `OOM command not allowed` 或 `READONLY You can't write against a read only replica`，连续 3 次后熔断打开。

处置：

1. 查看内存与策略：
   ```bash
   # K3s（Compose 去掉 kubectl 前缀并改用 docker compose exec redis）
   kubectl -n reliable-trade exec redis-0 -- sh -ec 'redis-cli INFO memory | grep -E "used_memory_human|maxmemory"'
   ```
2. 因 Redis 中无交易状态，可直接清空当前库并释放内存：
   ```bash
   kubectl -n reliable-trade exec redis-0 -- sh -ec 'redis-cli FLUSHDB'
   ```
3. 若因副本误切为只读，恢复主节点或重建单副本 StatefulSet 后确认可写（`redis-cli SET rt:probe 1 EX 5`）。

### 场景 D：AOF 持久化文件损坏导致 Redis 无法启动

症状：Redis 日志报 `Bad file format reading the append only file` 并循环重启。

处置（优先尝试修复；因数据全部可重建，也可直接空库启动，RTO 秒级）：

```bash
# 方式 1：直接清空损坏的数据目录后空库拉起（最快，无交易数据损失）
kubectl -n reliable-trade scale statefulset/redis --replicas=0
# 清理 PVC 内 /data/redis/appendonlydir 后恢复副本（或删除并重建 redis PVC）
kubectl -n reliable-trade scale statefulset/redis --replicas=1
kubectl -n reliable-trade rollout status statefulset/redis
```

### 场景 E：临时主动摘除 Redis（止损或维护）

若 Redis 抖动严重或需要长时间维护，可通过环境变量显式进入纯降级模式，避免反复半开探测：

- 设置 `RT_REDIS_ADDR=""`（禁用全部 Redis 调用），或设置 `RT_REDIS_STOCK_CACHE_TTL="0s"`（仅关闭库存读缓存）。

## 5. 恢复后验收清单

Redis 恢复在线后，按顺序确认以下各项（**全程无需重启应用**）：

1. **就绪状态恢复**：`/readyz` 返回 HTTP `200`，且 `status == "ok"`、`checks.redis == "ok"`。
2. **指标与告警恢复**：
   - `rt_redis_available == 1`；
   - `rt_redis_recoveries_total` 递增；
   - `RTRedisDegraded` 告警解除。
3. **缓存与限流恢复**：
   - 连续两次调用 `GET /api/v1/inventories/<sku>`，`rt_redis_operations_total{feature="inventory_stock",result="hit"}` 递增；
   - `rt_redis_fallback_total` 停止增长。
4. **交易对账**：运行只读对账，确认故障与恢复全过程交易数据零差异：
   ```bash
   go run ./cmd/reconcile -since 24h -tenant <tenant_id> -dry-run
   # 期望：ERROR 0，WARN 0
   ```
