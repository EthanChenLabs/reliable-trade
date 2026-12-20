# Runbook：Outbox、RabbitMQ 业务消息与死信重放

适用于本地 Compose（`deploy/compose`）和单节点 K3s（`deploy/k8s`）实验环境。演练记录见 [2026-12-20 Outbox 与 RabbitMQ 业务消息演练](../reports/2026-12-20-outbox-mq.md)，对应 [Issue #62](https://github.com/EthanChenLabs/reliable-trade/issues/62)。

## 1. 消息拓扑与事件信封

### 1.1 RabbitMQ 拓扑

每个消费者 `<consumer>` 拥有独立的「主队列 + 延迟重试队列 + 死信队列」，重试与死信重放都经 `rt.events.direct` 按主队列名精准投递，不会重复打扰同一 topic 下的其他消费者：

| 资源 | 类型 / 命名 | 说明 |
| --- | --- | --- |
| `rt.events` | Topic Exchange（durable） | Outbox Relay 发布入口，routing key 即 `event_type` |
| `rt.events.direct` | Direct Exchange（durable） | 延迟重试回流与 DLQ 重放入口，routing key 为主队列名 |
| `rt.events.dlx` | Direct Exchange（durable） | 死信路由交换机，routing key 为主队列名 |
| `rt.q.<consumer>` | Durable Queue | 消费者主队列（绑定 `rt.events` 与 `rt.events.direct`） |
| `rt.q.<consumer>.retry` | Durable Queue | 延迟重试队列，消息携带逐次指数退避 `Expiration`，到期后经 `rt.events.direct` 回到主队列 |
| `rt.q.<consumer>.dlq` | Durable Queue | 死信队列，保存不兼容版本、畸形报文与重试耗尽的消息 |

当前内置事件与消费者：

| 事件类型 | 稳定 `event_id` | 写入事务边界 | 消费者 | 业务副作用 |
| --- | --- | --- | --- | --- |
| `order.paid` | `evt_order_paid_<order_no>` | 支付回调 `MarkPaid` 同事务 | `order.notifier` | 同事务写入 `mq_consumed_events` 与 `order_notifications` |
| `refund.requested` | `evt_refund_req_<refund_no>` | 申请用户退款 / 迟到支付建退款单同事务 | `refund.executor` | 幂等执行模拟退款并记录 `mq_consumed_events`（保留 MySQL 扫描器兜底兼容 V0.3） |

### 1.2 消息信封与兼容策略

所有消息体统一为 `outbox.Envelope` JSON：

```json
{
  "event_id": "evt_order_paid_O20261220...",
  "event_type": "order.paid",
  "schema_version": 1,
  "tenant_id": 1,
  "aggregate_type": "order",
  "aggregate_id": "O20261220...",
  "producer": "v0.4.0",
  "occurred_at": "2026-12-20T08:00:00Z",
  "payload": { "...": "..." }
}
```

版本兼容约定：

1. **兼容增量演进（不升主版本 `schema_version`）**：在信封或 `payload` 中新增可选字段。消费端反序列化时不禁止未知字段，缺失字段取安全零值——因此旧消费者可处理新版兼容消息，新消费者也可处理旧版消息。
2. **不兼容破坏性变更（提升 `schema_version`）**：消费者配置 `[MinVersion, MaxVersion]`。收到超出区间的消息时返回 `ErrUnsupportedVersion`，**不进重试队列**，直接附带 `x-dlq-reason: unsupported_version` 隔离到死信队列并 ACK 原消息，避免阻塞队列。
3. **升级顺序**：引入新版本消息时，先灰度/升级消费者使其支持 `[1, 2]`，再让生产者开始发 `v2`；若意外先发了 `v2`，消息会安全停留在 DLQ，待消费者升级后用 `devtool mq-replay` 重放恢复。

## 2. 投递与消费可靠性保证

- **发布端（Outbox + Publisher Confirm）**：
  - 业务状态变更与 `outbox_events` 在同一 MySQL 事务提交；
  - `worker` 中的 Outbox Relay 按 `FOR UPDATE SKIP LOCKED` 短事务领取 30 秒租约（`outbox.lease_duration`），在事务外调用 `mq.Conn.PublishConfirm` 等待 broker 确认，确认后再更新为 `PUBLISHED`；
  - RabbitMQ 断线或确认失败时留在 `PENDING`，按指数退避（500ms 起，封顶 30s）自动重试，恢复后自动补发。
- **消费端（事务内去重 + 提交后 ACK）**：
  - `RunTx` 消费者在单个 MySQL 事务内先写 `mq_consumed_events(consumer, event_id)`，命中唯一键则跳过业务副作用直接 ACK；未命中则在同一事务内执行业务写入，事务提交成功后才发送手动 `Ack`。
  - 业务处理失败时事务整笔回滚（不留去重记录），按 `x-retry-count` 路由到 `.retry` 队列（退避 `1s, 2s, 4s...`），达到 `consumer_max_retries`（默认 3）后路由到 `.dlq`（`x-dlq-reason: max_retries_exceeded`）。
  - 消费者提交 DB 事务后、发送 ACK 前崩溃或断连时，RabbitMQ 会自动重投，下一消费者命中 `mq_consumed_events` 唯一键去重并 ACK，保证副作用只生效一次。

## 3. 监控指标与告警

| 指标 | 说明 |
| --- | --- |
| `rt_outbox_pending` | 当前处于 `PENDING` 等待发布的 Outbox 积压数 |
| `rt_outbox_published_total{event_type,result}` | Outbox 发布计数（`ok` / `error`） |
| `rt_mq_consumed_total{consumer,event_type,result}` | 消费结果计数（`applied` / `duplicate` / `retry` / `dlq`） |

告警规则 `RTRedisDegraded` 与 `RTMQDeadLetters` 定义在 [deploy/k8s/observability/reliable-trade.rules.yml](../../deploy/k8s/observability/reliable-trade.rules.yml)：当任意消费者在 5 分钟内出现新增死信并持续 1 分钟时，触发 `RTMQDeadLetters`（`severity: warning`）。

## 4. 死信排查与安全重放

使用 `cmd/devtool mq-replay`（读取 `RT_RABBITMQ_URL` 或 `-config`）：

### 4.1 只读查看死信（不修改队列）

```bash
# 查看 order.notifier 死信队列前 100 条（-dry-run 不消费、不重放）
go run ./cmd/devtool mq-replay -consumer order.notifier -dry-run
```

输出会列出每条死信的 `event_id`、`type`、`schema_version`、`reason`、`retries` 与 `err`：

- `reason=unsupported_version`：先将对应 `worker` 升级到支持该 `schema_version` 的版本，再按原因过滤重放。
- `reason=max_retries_exceeded`：确认下游故障或数据异常已修复后重放。
- `reason=invalid_envelope`：报文损坏或缺失必填字段，排查生产者 bug，勿盲目重放。

### 4.2 按条件安全重放

```bash
# 仅重放因版本不兼容隔离的死信
go run ./cmd/devtool mq-replay -consumer order.notifier -reason unsupported_version

# 仅重放重试耗尽的死信（限制前 50 条）
go run ./cmd/devtool mq-replay -consumer order.notifier -reason max_retries_exceeded -limit 50

# 重放单条指定事件
go run ./cmd/devtool mq-replay -consumer order.notifier -event-id evt_order_paid_O20261220...
```

重放工具会重置 `x-retry-count=0`、清除旧的死信诊断 header、附加 `x-replayed-at`，经 `rt.events.direct` 以 **Publisher Confirm** 投递回目标消费者主队列，确认成功后再 ACK 死信队列中的原消息；未匹配过滤条件的消息在关闭 channel 时原样保留在 DLQ 中。

## 5. 故障与回滚处置

| 场景 | 现象 | 处理 |
| --- | --- | --- |
| RabbitMQ 临时中断 | `rt_rabbitmq_connected == 0`，`rt_outbox_pending` 上升，核心下单与支付回调仍正常 | 修复或重启 RabbitMQ；`worker` 自动重连并补发 `PENDING` 事件，无需重启应用 |
| 从 V0.4 回滚到 V0.3 | V0.3 `worker` 不消费 RabbitMQ，`outbox_events` 停留在 `PENDING` | 迁移 `000009` 为纯 Expand，V0.3 可安全运行；待执行退款仍由 V0.3 的 MySQL 扫描器兜底完成；重新升级回 V0.4 后，积压事件会补发且按幂等去重不重复生效 |
| 消费端重试积压 | `rt_mq_consumed_total{result="retry"}` 持续上升 | 查看 `worker` 日志中的消费错误，修复下游异常后消息会自动恢复；若已转入 DLQ，按第 4 节重放 |

恢复后运行只读对账确认零差异：

```bash
go run ./cmd/reconcile -since 24h -dry-run
```
