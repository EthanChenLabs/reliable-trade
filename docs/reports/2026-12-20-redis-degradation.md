# 演练报告：Redis 宕机、网络黑洞降级与自动恢复

- 日期：2026-12-20
- 环境：本地 Docker Compose（MySQL 8.4、Redis 7.4、RabbitMQ 4.1）+ 两个独立编译运行的 `cmd/server` 实例（`srv1`、`srv2`）
- 手册：[Runbook：Redis 降级与故障恢复](../runbooks/redis-recovery.md)

## 背景与改动

V0.3 之前，`app.Open` 在启动阶段强依赖 Redis `Ping`，`/readyz` 也将 Redis 注册为阻塞性检查；Redis 故障会导致所有 Pod 就绪失败并被摘流，且新副本无法启动。同时业务侧尚未真正接入 Redis 缓存与分布式限流。

本次改动按 [ADR 0002](../adr/0002-modular-monolith-mysql-rabbitmq.md) 边界落地：

1. **熔断降级客户端（`internal/platform/cache`）**：设置短超时（默认建连 `500ms`、读写 `200ms`、禁用驱动内部重试），连续失败达到阈值（默认 3 次）打开熔断器，冷却期（默认 `10s`）内微秒级快速失败返回 `ErrDegraded`；启动探测失败不阻塞进程，直接进入降级态；冷却期满放行单次半开探测或 `/readyz` 探活成功时自动关闭熔断器。
2. **可选就绪检查（`internal/platform/health`）**：新增 `AddOptional`。Redis 故障时 `/readyz` 返回 HTTP `200`（`status="degraded"`、`checks.redis="degraded"`），不触发 K8s 摘流，也不附加 `Connection: close`；MySQL 或 RabbitMQ 故障仍返回 `503`。
3. **两类业务接入与自动降级**：
   - `GET /api/v1/inventories/:sku`：按 `rt:inv:stock:t<tenant_id>:<sku>` 做短 TTL（默认 `5s`）Cache-Aside 缓存；故障或熔断时自动直连 MySQL。所有写路径（下单、预占、确认、释放、回补）仍 100% 走 MySQL 事务。
   - `/v1/auth/*` 与 `/api/v1/auth/*`：多实例共享 Redis 固定 1 分钟窗口限流；故障或熔断时自动回退为单实例本地固定窗口限流，不返 500/503。
4. **可观测与告警**：导出 `rt_redis_available`、`rt_redis_degradations_total`、`rt_redis_recoveries_total`、`rt_redis_operations_total`、`rt_redis_fallback_total`，并在 `deploy/k8s/observability/reliable-trade.rules.yml` 新增 warning 告警 `RTRedisDegraded`（持续 1 分钟触发，不中止灰度）。

## 实操演练（真实容器停启 + 空库恢复）

使用默认配置启动 `srv1`（`:18080` / 指标 `:19090`），接入 Compose 中的 MySQL 8.4、Redis 7.4 与 RabbitMQ 4.1：

| 阶段 | 动作 | `/readyz` | 关键指标（`srv1`） | 业务验证 |
| --- | --- | --- | --- | --- |
| 1. 正常态 | 注册登录、连续查询 2 次 `SKU-001` | `200 ok`（三项均为 `ok`） | `available=1`，`auth_rate_limit/ok=2`，`inventory_stock/miss=1`，`hit=1` | 库存 `available=99`，二次查询命中缓存 |
| 2. 停 Redis | `docker compose stop redis`；连续查 3 次库存触发熔断，再查 10 次测延迟 | `200 degraded`（`redis="degraded"`，`mysql="ok"`） | `available=0`，`degradations=1`，`fallback/error=3`，`fallback/circuit_open=10` | 熔断后 10 次库存查询总耗时 **19.44 ms**（均值 1.94 ms） |
| 2. 无 Redis 冷启动 | Redis 停机状态下启动新实例 `srv2`（`:18081`） | `srv2`: `200 degraded` | `srv2` 启动不阻塞，直接进入降级态 | 新实例立即可承接流量 |
| 2. 降级态交易 | 持续执行 20 笔「下单 → 支付 → 模拟回调」 | 保持 `200 degraded` | `fallback` 仅来自读缓存，交易写入无报错 | **20 / 20 全部 `PAID`**，`SKU-001` 库存 99 → 79 |
| 3. 空库恢复 | `docker compose up -d --wait redis` 并 `FLUSHDB`（**不重启 `srv1`/`srv2`**） | `srv1` 与 `srv2` 均自动回到 `200 ok` | `available=1`，`recoveries=1`；再次查 2 次库存后 `miss=2`、`hit=2` | 读回实时库存 `available=79` 并重建缓存 |

演练结束后执行只读对账（`cmd/reconcile -since 2h -dry-run`）：

- 范围：7 个租户、28 笔订单、9 个 SKU（含本轮 20 笔降级期成交订单）。
- 结果：**`ERROR 0，WARN 0`**，耗时 `55ms`。

## 自动化测试覆盖

1. **单元测试（无需外部依赖）**：
   - `internal/platform/cache/redis_test.go`：内存 RESP stub 覆盖空地址禁用、启动不可达降级后恢复、`ErrMiss` 不触发熔断、连续错误打开熔断、黑洞挂起时冷却期快速失败（< 20ms）、半开单探测失败重回冷却与恢复关闭。
   - `internal/platform/health/health_test.go`：`TestReadyOptionalDegraded` 覆盖可选依赖降级返回 200 且不附加 `Connection: close`，必须依赖失败仍返回 503。
   - `internal/inventory/cache_test.go`：`TestStockCacheHitAndTenantIsolation` 验证命中缓存零 SQL 查询及多租户键隔离。
   - `internal/user/module_test.go`：`TestRateLimitFallsBackToLocalWhenRedisDegraded` 验证 Redis 降级时回退本地限流并累加 `rt_redis_fallback_total`。
2. **集成测试（真实 MySQL + 真实 Redis + 可切断/黑洞 TCP 代理）**：
   - `internal/platform/cache/redis_test.go`：`TestRealRedisFaultProxyDegradeAndRecover`
   - `tests/integration/redis_degradation_test.go`：`TestRedisDegradationAndRecovery`（含双实例共享分布式限流、静默丢包黑洞下快速失败、无 Redis 冷启动、降级期间完整下单/支付/取消闭环、网络分区恢复后短 TTL 自然过期重建与对账零差异）。
3. **Prometheus 规则测试**：
   - `promtool check config prometheus.yml` 与 `promtool test rules rules_test.yml` 通过（39 条规则，含 `RTRedisDegraded` 触发与恢复用例）。

## 复跑命令

```bash
# 单元测试 + 竞态检测
go test -race ./...

# 真实中间件集成测试（端口按 deploy/compose/.env 调整）
RT_TEST_MYSQL_DSN='rt:rt@tcp(127.0.0.1:13306)/reliable_trade?parseTime=true&loc=UTC' \
RT_TEST_REDIS_ADDR='127.0.0.1:16379' \
RT_TEST_RABBITMQ_URL='amqp://rt:rt@127.0.0.1:15673/' \
go test -race -count=1 ./internal/platform/cache/... ./internal/platform/mq/... ./tests/integration/...

# Prometheus 规则验证
cd deploy/k8s/observability
docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool prom/prometheus:v3.17.0 check config prometheus.yml
docker run --rm -v "$PWD:/w" -w /w --entrypoint promtool prom/prometheus:v3.17.0 test rules rules_test.yml
```
