# 核心业务状态机

> 状态：v0.2（2026-12-11）· 对应计划 §03 MVP 范围、§04 V0.1a/V0.1b、§06 验收场景
> 已实现订单创建、取消、超时关闭、关联支付单关闭、支付成功 / 失败回调、迟到支付自动建退款单（第 7 节列出实现细节）。
> 退款仅支持模拟渠道全额退款。实现时如有偏离，先改本文或记录 ADR。

## 1. 通用约定

1. **状态只能沿图中的边迁移**。图中没有的迁移一律拒绝，返回业务错误（如 `409 ORDER_STATE_CONFLICT`），并记录日志。
2. **迁移用条件更新实现**（乐观并发），不先查后改：

   ```sql
   UPDATE orders
      SET status = 'PAID', version = version + 1, paid_at = NOW(3)
    WHERE tenant_id = ? AND id = ? AND status = 'PENDING_PAYMENT' AND version = ?;
   -- affected rows = 0 → 已被其他请求迁移，重新读取后按幂等规则处理
   ```

3. **同一业务动作的跨聚合迁移放在一个本地事务里**（订单 + 预占 + 库存 + 支付在同一个 MySQL 库，V0.1 不需要分布式事务）。V0.4 引入 Outbox 后，对外事件与状态迁移同事务写入 outbox 表。
4. **重复请求是常态**：目标状态已达成的重复迁移视为成功并返回当前结果（幂等），而不是报错。例如重复的"支付成功"回调遇到已 `PAID` 的订单，直接返回成功。
5. **终态不可离开**：图中标为终态（`[*]`）的状态不再迁移；纠错一律通过新的补偿记录（如退款单），不改写历史状态。
6. **每次迁移写一条 `order_status_logs`**（from、to、事件、操作者、request_id），用于审计与对账排查。
7. 所有时间用 UTC，`DATETIME(3)` 存储。

## 2. 订单（orders.status）

```mermaid
stateDiagram-v2
    [*] --> PENDING_PAYMENT: 创建订单（同事务预占库存）
    PENDING_PAYMENT --> PAID: 支付成功回调
    PENDING_PAYMENT --> CANCELLED: 用户取消
    PENDING_PAYMENT --> CLOSED: 支付超时（定时任务）
    PAID --> REFUNDING: 发起退款
    REFUNDING --> REFUNDED: 退款成功回调
    REFUNDING --> PAID: 退款失败
    CANCELLED --> [*]
    CLOSED --> [*]
    REFUNDED --> [*]
```

| 状态 | 含义 | 库存预占 | 支付单 |
|---|---|---|---|
| `PENDING_PAYMENT` | 已下单、库存已预占，等待支付 | `RESERVED` | 无 / `PENDING` |
| `PAID` | 已支付，库存已确认扣减。MVP 无发货流程，`PAID` 即交易完成 | `CONFIRMED` | `SUCCEEDED` |
| `CANCELLED` | 支付前用户主动取消（终态） | `RELEASED` | 无 / `CLOSED` |
| `CLOSED` | 超时未支付，系统关闭（终态） | `RELEASED` | 无 / `CLOSED` |
| `REFUNDING` | 退款处理中 | `CONFIRMED` | `SUCCEEDED` |
| `REFUNDED` | 已全额退款（终态） | `RESTOCKED` | `REFUNDED` |

关键规则：

- **创建**：校验 `(tenant_id, idempotency_key)` 唯一 → 同事务插入订单、订单明细、预占记录并扣减可用库存。任一商品库存不足则整单回滚，不产生订单。重复的幂等键返回第一次的订单。
- **取消 / 超时关闭与支付成功的竞争**：两者都是以 `status = 'PENDING_PAYMENT'` 为条件的更新，只有一个能成功。
  - 如果取消或超时关单先完成，迟到的成功回调会将支付单记为 `SUCCEEDED`，订单保持 `CANCELLED` 或 `CLOSED`。系统自动创建待执行的全额退款单，对账报告标记为“迟到支付”。
  - 如果支付先成功，取消返回 `409`，超时任务跳过该订单。
- **超时**：`expires_at = created_at + 15 分钟`（可配置）。关闭任务按 `(status, expires_at)` 索引扫描，每条单独事务处理，可重复执行。
- **MVP 只支持整单全额退款**，部分退款留到后续版本。退款失败回到 `PAID`，允许再次发起。

## 3. 支付单（payments.status）

一个订单同一时刻最多一个 `PENDING` 支付单。支付单号 `payment_no` 全局唯一，是模拟支付渠道回调时唯一的定位依据。

```mermaid
stateDiagram-v2
    [*] --> PENDING: 发起支付
    PENDING --> SUCCEEDED: 回调 success
    PENDING --> FAILED: 回调 failed
    PENDING --> CLOSED: 订单取消 / 超时 / 支付过期
    SUCCEEDED --> REFUNDED: 退款单成功
    FAILED --> [*]
    CLOSED --> [*]
    REFUNDED --> [*]
```

| 状态 | 含义 |
|---|---|
| `PENDING` | 已向模拟渠道发起，等待回调 |
| `SUCCEEDED` | 渠道确认扣款成功 |
| `FAILED` | 渠道确认失败（终态，订单仍为 `PENDING_PAYMENT`，可新建支付单重试） |
| `CLOSED` | 订单不再需要支付（终态） |
| `REFUNDED` | 已全额退款（终态） |

回调处理规则：

1. 先按 `(channel, channel_txn_id, kind)` 写入 `payment_callbacks`，唯一键冲突说明是重投 → 直接返回成功（**回调去重**）。
2. 校验签名、金额、币种与支付单一致；不一致记为异常回调，不迁移状态，进入对账。
3. 同一事务内：迁移支付单 → 迁移订单 → 确认库存预占。
4. **`CLOSED` 支付单收到 success 回调**（渠道侧已扣款）：支付单仍记为 `SUCCEEDED`（以渠道事实为准），订单不变，自动创建退款单。这是图中唯一"从终态出来"的例外，需在代码中显式处理并记日志。

### 退款单（refunds.status）

```mermaid
stateDiagram-v2
    [*] --> PENDING: 创建退款单（幂等键）
    PENDING --> PROCESSING: worker 领取
    PROCESSING --> PENDING: 明确失败，退避后重试
    PROCESSING --> SUCCEEDED: 渠道回调 success
    PROCESSING --> FAILED: 第三次明确失败
    PENDING --> SUCCEEDED: 成功通知先于领取记录
    SUCCEEDED --> [*]
    FAILED --> [*]
```

退款单成功时同事务将支付单改为 `REFUNDED`。用户退款同时将订单从 `REFUNDING` 改为 `REFUNDED`，预占从 `CONFIRMED` 改为 `RESTOCKED` 并回补库存。迟到支付只改退款单和支付单，不改变订单与库存。用户退款最终失败时订单恢复 `PAID`。

## 4. 库存预占（inventory_reservations.status）

每个订单明细对应一条预占记录。库存表 `inventories` 维护两个数量：`available`（可售）与 `reserved`（已预占未确认）。

```mermaid
stateDiagram-v2
    [*] --> RESERVED: 下单预扣
    RESERVED --> CONFIRMED: 订单支付成功
    RESERVED --> RELEASED: 订单取消 / 超时关闭
    CONFIRMED --> RESTOCKED: 订单退款成功
    RELEASED --> [*]
    RESTOCKED --> [*]
```

| 迁移 | 库存数量变化（同一事务，条件更新） |
|---|---|
| → `RESERVED` | `available -= n, reserved += n`，条件 `available >= n`；影响行数为 0 即库存不足 |
| `RESERVED` → `CONFIRMED` | `reserved -= n`（实际售出） |
| `RESERVED` → `RELEASED` | `reserved -= n, available += n` |
| `CONFIRMED` → `RESTOCKED` | `available += n`（MVP 假设退款即退货入库） |

不变量（对账脚本校验，检查项全表见 [reconciliation.md](reconciliation.md)）：

- 任意时刻 `available >= 0`、`reserved >= 0`。
- 每个 SKU：`reserved = Σ 状态为 RESERVED 的预占数量`。
- 每个 SKU：`初始库存 + 入库调整 = available + reserved + Σ CONFIRMED 数量`（需要入库流水表，目前只在集成测试里按已知初始库存校验）。

## 5. 三者联动总览

```mermaid
sequenceDiagram
    autonumber
    participant C as 客户端
    participant O as order 模块
    participant I as inventory 模块
    participant P as payment 模块
    participant G as 模拟支付渠道

    C->>O: POST /orders (Idempotency-Key)
    O->>I: 预占库存（同事务）
    O-->>C: 201 PENDING_PAYMENT
    C->>P: POST /orders/{no}/payments
    P->>G: 发起支付 (payment_no)
    G-->>P: 回调 success (可能重复投递)
    P->>P: payment_callbacks 去重
    P->>O: 订单 → PAID（同事务）
    O->>I: 预占 → CONFIRMED（同事务）
    P-->>G: 200 OK
```

## 6. 与验收场景的对应（计划 §06）

| 验收场景 | 由哪条规则保证 |
|---|---|
| 重复支付回调 | `payment_callbacks` 唯一键 + 条件更新 + 幂等返回 |
| 重复下单请求 | `orders (tenant_id, idempotency_key)` 唯一键 |
| 取消与支付并发 | 以 `PENDING_PAYMENT` 为条件的更新只有一个成功；迟到支付自动退款 |
| 发布中断导致半完成 | 单事务迁移；超时任务与对账兜底 |
| 无重复扣减 | 预占记录按 `(tenant_id, order_item_id)` 唯一，库存条件更新 |

## 7. 实现约定

| 约定 | 说明 |
|---|---|
| 幂等键 | `Idempotency-Key` 头必填（8–64 位 `[A-Za-z0-9_.:-]`）。订单行先插入以"占住"键，并发相同请求在唯一索引上等待，第一个提交后其余读取已有订单返回 `200` + `Idempotent-Replayed: true`。`orders.request_hash` 存规范化请求（SKU 合并排序）的 SHA-256，同键不同请求（或不同用户）返回 `422 IDEMPOTENCY_KEY_REUSED`。下单失败整单回滚，键不被占用，可原样重试 |
| 加锁顺序 | 订单 → 支付单 → 退款单（若有）→ 预占 / 库存（按 `product_id` 升序）。回调先用 `payment_no` 或 `refund_no` 无锁反查租户与订单，再按此顺序加锁 |
| 超时关单 | worker 按 `(expires_at, id)` 翻页，逐单恢复租户上下文、按主键锁定并复核状态与截止时间。同事务关闭待支付单、释放预占、写 `TIMEOUT` 日志。支付单沿用订单截止时间。单笔失败下一轮重试，收到 SIGTERM 后只处理当前批次，最长等待 `app.shutdown_timeout` |
| 回调去重 | `payment_callbacks` 插入与状态迁移在同一事务，失败时一起回滚。签名错误返回 `401`，报文错误返回 `400`，退款单尚不可见返回 `503`，渠道可用原流水重投。业务处理完成返回 `200` 和 `result` |
| 拒绝的回调 | 金额 / 币种不一致、未知 `payment_no`、`FAILED` 或 `SUCCEEDED` 支付单再收到 success：记 `REJECTED`、不迁移状态，留给对账 |
| 迟到支付 | `CLOSED` 支付单，或 `PENDING` 支付单但订单已非 `PENDING_PAYMENT`：支付单记 `SUCCEEDED`，订单不变，创建 `LATE_PAYMENT` 退款单（幂等键 `LATE_PAYMENT:<payment_no>`） |
| 发起支付 | 锁订单后检查 `PENDING_PAYMENT` 且未过 `expires_at`（`409 ORDER_EXPIRED`）；已有 `PENDING` 支付单直接返回 |
| 归属 | 订单只对下单用户可见；同租户其他用户、其他租户一律 `404` |
