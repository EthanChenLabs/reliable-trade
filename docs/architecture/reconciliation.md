# 对账

> 状态：v0.1（2026-12-11）· 对应计划 §03"对账"、§09 第 5 项 · 代码：`internal/reconcile`、`cmd/reconcile`

对账是**只读的旁路校验**：按[状态机文档](state-machines.md)约定的不变量直接查库，不修改任何业务数据，只把问题写进 `reconciliation_runs` / `reconciliation_issues`，由人工或后续的补偿任务处理。它刻意不复用业务模块的代码，避免同一个 bug 同时"骗过"业务和对账。

## 运行方式

| 参数 | 默认 | 说明 |
|---|---|---|
| `-tenant` | `0` | 只对账该租户；`0` = 全部租户（租户不存在时报错退出） |
| `-since` / `-from` / `-to` | 最近 24 小时 | 窗口 `[from, to)`，作用于订单创建时间与回调接收时间；库存检查是时点快照，不受窗口限制 |
| `-grace` | `5m` | 超过支付截止多久仍为 `PENDING_PAYMENT` 才报 `ORDER_OVERDUE` |
| `-dry-run` | 关 | 只输出报告，不写库 |
| `-strict` | 关 | WARN 也返回退出码 2 |
| `-format` | `text` | `text` / `json` |

退出码：`0` 无 ERROR，`2` 有 ERROR（或 `-strict` 下有 WARN），`1` 运行失败。可直接用于 cron、发布后检查与压测收尾。

**一致性**：每个租户的全部检查在一个只读、可重复读事务里完成，看到同一个快照，不会因为在途事务误报。
**租户边界**（ADR 0001 系统任务例外）：跨租户的只有 `SystemScanTenants`（列租户）和"无法归属租户的被拒回调"扫描；其余查询都按单个租户、显式带 `tenant_id`。
**规模**：订单按 `(created_at, id)` 键集分页，每批 500；用到迁移 000007 新增的 `orders (tenant_id, created_at)` 与 `payment_callbacks (result, received_at)` 索引。

## 检查项

| 类型 | 级别 | 规则 | ref_no | 常见原因 / 处理 |
|---|---|---|---|---|
| `STOCK_RESERVED_DRIFT` | ERROR | `inventories.reserved = Σ RESERVED 预占`，且 `available、reserved ≥ 0` | SKU | 手工改库、绕过服务写库存；按预占记录重算 `reserved` |
| `ORDER_TOTAL_MISMATCH` | ERROR | 订单总额 = Σ 明细金额，且至少一条明细 | order_no | 手工改单 |
| `RESERVATION_MISMATCH` | ERROR | 每条明细一条预占，状态与订单对应（待支付→RESERVED，已支付/退款中→CONFIRMED，取消/关闭→RELEASED，已退款→RESTOCKED） | order_no | 半完成的迁移 |
| `STATUS_LOG_MISMATCH` | ERROR | 最后一条 `order_status_logs.to_status` = 订单状态 | order_no | 迁移漏写日志或绕过状态机 |
| `UNKNOWN_ORDER_STATUS` | ERROR | 订单状态在状态机内 | order_no | — |
| `PAYMENT_AMOUNT_MISMATCH` | ERROR | 每张支付单金额、币种 = 订单 | payment_no | — |
| `PAYMENT_STATE_MISMATCH` | ERROR | 订单已离开 `PENDING_PAYMENT` 时不能还有 `PENDING` 支付单 | payment_no | 取消 / 关闭时未同事务关闭支付单 |
| `PAYMENT_NOT_APPLIED` | ERROR | 订单待支付时不能有 `SUCCEEDED` 支付单 | payment_no | 回调只提交了一半；按渠道事实补迁移 |
| `PAID_WITHOUT_PAYMENT` | ERROR | 已支付 / 退款中订单要有 `SUCCEEDED` 支付单；已退款订单要有 `REFUNDED` 支付单 | order_no | 手工改单 |
| `LATE_PAYMENT_NO_REFUND` | ERROR | 迟到或重复的成功支付必须有 `LATE_PAYMENT` 退款单 | payment_no | 资金风险，优先处理 |
| `LATE_PAYMENT` | WARN | 迟到或重复的成功支付，退款未完成 | payment_no | 检查 worker 和退款进度，成功后告警消失 |
| `REFUND_MISMATCH` | ERROR | 退款金额、归属、状态或数量与订单及支付不一致 | refund_no / payment_no / order_no | 查看 detail.reason，核对支付、退款与订单状态 |
| `REFUND_FAILED` | ERROR | 迟到支付退款已耗尽重试 | refund_no | 核查渠道结果，人工跟进 |
| `ORDER_OVERDUE` | WARN | 超过支付截止 + grace 仍为 `PENDING_PAYMENT` | order_no | 检查 worker 是否运行、扫描积压和关单错误日志 |
| `CALLBACK_REJECTED` | WARN | 窗口内被拒的渠道回调（金额不符、未知支付单等），detail 带原始报文 | payment_no | 未知支付单的回调 `tenant_id = 0`，只在全租户运行时出现 |

"迟到或重复的成功支付"：订单已取消 / 关闭时的成功支付；或订单已支付时，除最早成功的那一笔之外的成功支付。已变为 `REFUNDED` 的视为闭环，不再报告。

## 暂不校验

- **库存守恒** `初始库存 + 入库调整 = available + reserved + Σ CONFIRMED`：需要入库流水表（`inventory_adjustments`，按需引入）提供可信的初始量。集成测试在已知初始库存下校验它。
- **与渠道账单核对**：模拟渠道没有对账文件，接入真实渠道时再加。

## 测试

- `internal/reconcile/check_test.go`：各检查规则的单元测试（纯函数）。
- `tests/integration/reconcile_test.go`：正常业务流只报迟到支付；逐项注入故障并确认被检出；窗口与分页；全租户运行；**混合并发负载**（下单、支付、重投、失败重试、取消、取消与支付竞争、迟到支付）结束后库存守恒、对账只剩迟到支付。
- 原有的并发与回调集成测试结束时也会对本租户跑一次对账。
