# 应用指标（Prometheus）

server 与 worker 用 Prometheus 文本格式导出指标，供灰度分析（计划 §06）和日常监控使用。

## 抓取端点

| 进程 | 地址 | 说明 |
| --- | --- | --- |
| server | `:9090/metrics` | 独立监听，不挂在业务端口 8080 上。`metrics.addr` / `RT_METRICS_ADDR` 配置，设为空字符串关闭；不能与 `http.addr` 相同 |
| worker | `-health-addr` 端口的 `/metrics`（K8s 中为 `:8081`） | 与健康探针共用端口；worker 没有业务路由，该端口不对外暴露。未传 `-health-addr` 时不导出 |

server 收到 SIGTERM 后，指标端口在业务服务完全退出后才关闭，摘流期间仍可抓取。指标端口监听失败时进程按正常流程停机。

## 标签约定

- 所有 `rt_*` 指标带常量标签 `version`（构建版本，即 `-ldflags -X main.version`）和 `component`（`server` / `worker`）。灰度规则按 `version` 区分稳定版与金丝雀版。
- HTTP 指标的 `route` 是路由模板（如 `/api/v1/orders/:order_no`），不是原始路径；未匹配任何路由的请求记为 `route="unmatched"`、`method="other"`。
- 不使用租户 ID、用户 ID、订单号、支付单号等高基数标签。
- `/healthz`、`/readyz`、`/metrics` 不计入 HTTP 指标。

## 指标清单

### HTTP（server）

| 指标 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `rt_http_requests_total` | counter | `method` `route` `code` | 请求数，`code` 为 HTTP 状态码 |
| `rt_http_request_duration_seconds` | histogram | `method` `route` | 请求耗时，桶：5ms … 10s |
| `rt_http_requests_in_flight` | gauge | | 在途请求数 |

### 业务

| 指标 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `rt_order_create_total` | counter | `result` `code` | 下单结果。`result`：`success` 新建成功、`replayed` 幂等重放、`rejected` 4xx 业务拒绝（如 `INSUFFICIENT_STOCK`、`INVALID_ARGUMENT`）、`error` 5xx（`BUSY`、`DB_UNAVAILABLE`、`INTERNAL`）。`code` 为响应错误码，成功时为空 |
| `rt_payment_callbacks_total` | counter | `kind` `result` | 渠道回调处理结果。`kind`：`payment` / `refund`；`result`：`APPLIED` `DUPLICATE` `REJECTED`（业务结果），`invalid`（验签或报文错误），`error`（内部错误或 503，渠道会重投）。worker 进程内模拟退款回调也会计入 `kind="refund"` |
| `rt_order_expiry_closed_total` | counter | | worker 超时关闭的订单数 |
| `rt_order_expiry_failures_total` | counter | | 超时关单扫描或单笔关单失败次数 |
| `rt_order_expiry_backlog` | gauge | | 每轮扫描开始时，已过支付截止仍为待支付的订单数（`COUNT`，走 `idx_orders_status_expires`）。多副本 worker 各自上报，取 `max` |
| `rt_refund_executions_total` | counter | `result` | worker 执行退款：`applied` 渠道结果已入账、`skipped` 已被其他副本领取或无变化、`error` |

### 依赖

| 指标 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `rt_db_lock_conflicts_total` | counter | `route` | 锁等待超时（1205）或死锁（1213）导致返回 503 `BUSY` 的次数 |
| `rt_db_unavailable_total` | counter | `route` | 数据库连接类错误（拒绝连接、连接中断、连接数已满、超时等）导致返回 503 `DB_UNAVAILABLE` 的次数 |
| `go_sql_*` | 多种 | `db_name="mysql"` | 连接池：`go_sql_open_connections`、`go_sql_in_use_connections`、`go_sql_idle_connections`、`go_sql_max_open_connections`、`go_sql_wait_count_total`、`go_sql_wait_duration_seconds_total` 等 |
| `rt_redis_available` | gauge | | Redis 熔断器是否处于正常态（1 正常，0 降级态） |
| `rt_redis_degradations_total` | counter | | Redis 熔断器打开进入降级态的次数 |
| `rt_redis_recoveries_total` | counter | | Redis 从降级态自动恢复到正常的次数 |
| `rt_redis_operations_total` | counter | `feature` `result` | Redis 业务操作结果。`feature`：`inventory_stock` / `auth_rate_limit`；`result`：`hit`、`miss`、`ok`、`fallback` |
| `rt_redis_fallback_total` | counter | `feature` `reason` | 触发本地 / MySQL 降级路径的次数。`reason`：`circuit_open`（熔断快速失败）/ `error`（超时或服务端错误） |
| `rt_rabbitmq_connected` | gauge | | RabbitMQ 连接可用为 1，断线重连中为 0 |
| `rt_rabbitmq_reconnects_total` | counter | | 断线后重连成功次数 |
| `rt_outbox_pending` | gauge | | 当前处于 `PENDING` 状态等待发布的 Outbox 事件数 |
| `rt_outbox_published_total` | counter | `event_type` `result` | Outbox 中继发布结果（`ok` / `error`） |
| `rt_mq_consumed_total` | counter | `consumer` `event_type` `result` | RabbitMQ 业务消费结果（`applied` / `duplicate` / `retry` / `dlq`） |

Outbox 与业务消息拓扑、版本兼容和死信重放见 [Runbook：Outbox 与 RabbitMQ 业务消息](../runbooks/outbox-mq.md)。

另有 Go 运行时（`go_*`）与进程（`process_*`）指标。这两组不带 `version` / `component` 标签（`go_info` 自带的 `version` 是 Go 版本），按 Pod 标签区分。

## 灰度分析查询示例

以下是原始指标上的写法，`$v` 为待评估版本。集群内 Prometheus 已把它们做成按 `version` 聚合的记录规则（含基线与样本量），灰度分析优先查询记录规则，见 [Runbook：Prometheus 与灰度阈值](../runbooks/prometheus.md)。

数据库整体不可用时，稳定版与金丝雀版的 `rt_db_unavailable_total` 会同时上升；分析版本差异时应把它与只出现在某个版本的 5xx 区分开。

```promql
# 5xx 比例
sum(rate(rt_http_requests_total{component="server",version="$v",code=~"5.."}[5m]))
  / sum(rate(rt_http_requests_total{component="server",version="$v"}[5m]))

# P99 延迟
histogram_quantile(0.99,
  sum by (le) (rate(rt_http_request_duration_seconds_bucket{component="server",version="$v"}[5m])))

# 下单成功率（排除幂等重放和 4xx 业务拒绝，只看服务端是否可靠）
sum(rate(rt_order_create_total{version="$v",result="success"}[5m]))
  / sum(rate(rt_order_create_total{version="$v",result=~"success|error"}[5m]))

# 锁冲突速率、数据库不可用速率、连接池等待
sum(rate(rt_db_lock_conflicts_total{version="$v"}[5m]))
sum(rate(rt_db_unavailable_total{version="$v"}[5m]))
sum(rate(go_sql_wait_count_total{db_name="mysql"}[5m]))

# Redis 可用状态与降级回源速率
rt_redis_available{component="server"}
sum by (feature, reason) (rate(rt_redis_fallback_total[5m]))

# Outbox 积压与 MQ 消费/死信速率
rt_outbox_pending
sum by (consumer, event_type, result) (rate(rt_mq_consumed_total[5m]))
```
