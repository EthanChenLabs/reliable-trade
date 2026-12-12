# 数据模型与 ER 图

> 状态：草案 v0.1（2026-12-11）· 对应计划 §03、§04.1，多租户决策见 [ADR 0001](../adr/0001-shared-table-multi-tenancy.md)
> 状态字段的取值与迁移规则见 [state-machines.md](state-machines.md)。本文是设计约定，表结构以 `migrations/` 为准。

## 1. 建模约定

| 约定 | 说明 |
|---|---|
| 租户 | 除 `tenants` 与 `payment_callbacks` 外，所有业务表都有 `tenant_id BIGINT UNSIGNED NOT NULL`，并作为联合唯一键与主要索引的**第一列** |
| 主键 | `id BIGINT UNSIGNED AUTO_INCREMENT`；对外暴露的是业务编号（`order_no`、`payment_no`），不暴露自增 ID |
| 业务编号 | `order_no` 租户内唯一；`payment_no`、`refund_no` **全局唯一**（回调不带 JWT，靠它反查租户，见 ADR 0001） |
| 金额 | `BIGINT` 存最小货币单位（分），另存 `currency CHAR(3)`；禁止浮点 |
| 状态 | `VARCHAR(32)`，取值由应用层枚举约束；配合 `version INT` 做乐观并发 |
| 时间 | `DATETIME(3)`，UTC；所有表有 `created_at`、`updated_at` |
| 外键 | 逻辑外键，**不建数据库外键约束**（便于 Expand/Contract 迁移与后续拆分），由应用层与对账脚本保证 |
| 删除 | 交易类数据不物理删除；用户、商品用 `status` 停用 |
| 字符集 | `utf8mb4` / `utf8mb4_0900_ai_ci`，引擎 InnoDB |

## 2. ER 图

```mermaid
erDiagram
    tenants ||--o{ users : "拥有"
    tenants ||--o{ products : "拥有"
    tenants ||--o{ orders : "拥有"
    users ||--o{ orders : "下单"
    products ||--|| inventories : "库存"
    orders ||--|{ order_items : "包含"
    products ||--o{ order_items : "被购买"
    order_items ||--|| inventory_reservations : "预占"
    inventories ||--o{ inventory_reservations : "被预占"
    orders ||--o{ order_status_logs : "迁移记录"
    orders ||--o{ payments : "支付尝试"
    payments ||--o{ refunds : "退款"
    payments ||--o{ payment_callbacks : "回调"
    refunds ||--o{ payment_callbacks : "回调"
    reconciliation_runs ||--o{ reconciliation_issues : "发现"

    tenants {
        bigint id PK
        varchar code UK "租户编码"
        varchar name
        varchar status "ACTIVE / SUSPENDED"
        datetime created_at
    }
    users {
        bigint id PK
        bigint tenant_id FK
        varchar email "UK(tenant_id, email)"
        varchar password_hash "bcrypt/argon2id"
        varchar role "ADMIN / CUSTOMER"
        varchar status
        datetime created_at
    }
    products {
        bigint id PK
        bigint tenant_id FK
        varchar sku "UK(tenant_id, sku)"
        varchar name
        bigint price_amount "分"
        char currency
        varchar status "ON_SALE / OFF_SALE"
        int version
    }
    inventories {
        bigint id PK
        bigint tenant_id FK
        bigint product_id FK "UK(tenant_id, product_id)"
        int available "可售, >= 0"
        int reserved "已预占, >= 0"
        int version
        datetime updated_at
    }
    orders {
        bigint id PK
        bigint tenant_id FK
        varchar order_no "UK(tenant_id, order_no)"
        varchar idempotency_key "UK(tenant_id, idempotency_key)"
        char request_hash "幂等键请求指纹"
        bigint user_id FK
        varchar status "见状态机"
        bigint total_amount "分"
        char currency
        int version
        datetime expires_at "支付截止"
        datetime paid_at
        datetime created_at
    }
    order_items {
        bigint id PK
        bigint tenant_id FK
        bigint order_id FK
        bigint product_id FK
        varchar sku "下单时快照"
        bigint unit_price "下单时快照"
        int quantity
        bigint line_amount
    }
    inventory_reservations {
        bigint id PK
        bigint tenant_id FK
        bigint order_item_id FK "UK(tenant_id, order_item_id)"
        bigint order_id FK
        bigint product_id FK
        int quantity
        varchar status "RESERVED / CONFIRMED / RELEASED / RESTOCKED"
        int version
    }
    order_status_logs {
        bigint id PK
        bigint tenant_id FK
        bigint order_id FK
        varchar from_status
        varchar to_status
        varchar event "PAY_SUCCEEDED / CANCEL / TIMEOUT ..."
        varchar operator "user:123 / system:closer"
        varchar request_id
        datetime created_at
    }
    payments {
        bigint id PK
        bigint tenant_id FK
        varchar payment_no UK "全局唯一"
        bigint order_id FK
        varchar channel "MOCK"
        varchar channel_txn_id "渠道流水号"
        bigint amount "分"
        char currency
        varchar status "见状态机"
        int version
        datetime succeeded_at
    }
    refunds {
        bigint id PK
        bigint tenant_id FK
        varchar refund_no UK "全局唯一"
        varchar idempotency_key "UK(tenant_id, idempotency_key)"
        bigint payment_id FK
        bigint order_id FK
        bigint amount "分, MVP = 支付金额"
        varchar reason "USER_REQUEST / LATE_PAYMENT"
        varchar status "PENDING / PROCESSING / SUCCEEDED / FAILED"
        tinyint attempts "已发起尝试次数"
        datetime next_attempt_at "下次重试或领取到期时间"
        int version
    }
    payment_callbacks {
        bigint id PK
        varchar channel "UK(channel, channel_txn_id, kind)"
        varchar channel_txn_id
        varchar kind "PAYMENT / REFUND"
        varchar ref_no "payment_no 或 refund_no"
        bigint tenant_id "反查后回填, 可空"
        json payload "原始报文"
        varchar result "APPLIED / DUPLICATE / REJECTED"
        datetime received_at
    }
    reconciliation_runs {
        bigint id PK
        bigint tenant_id "可空 = 全租户"
        datetime window_start
        datetime window_end
        varchar status "RUNNING / DONE / FAILED"
        int issue_count
    }
    reconciliation_issues {
        bigint id PK
        bigint run_id FK
        bigint tenant_id
        varchar type "LATE_PAYMENT / AMOUNT_MISMATCH / STOCK_DRIFT ..."
        varchar ref_no
        json detail
        varchar status "OPEN / RESOLVED"
    }
```

> Mermaid 的 `erDiagram` 不支持联合唯一键语法，联合键写在字段注释里（如 `UK(tenant_id, sku)`），完整索引见第 3 节。

## 3. 唯一键与主要索引

| 表 | 唯一键 | 主要索引（用途） |
|---|---|---|
| tenants | `(code)` | — |
| users | `(tenant_id, email)` | — |
| products | `(tenant_id, sku)` | `(tenant_id, status)` 商品列表 |
| inventories | `(tenant_id, product_id)` | — |
| orders | `(tenant_id, order_no)`、`(tenant_id, idempotency_key)` | `(tenant_id, user_id, created_at)` 我的订单；`(tenant_id, created_at)` 对账窗口扫描（迁移 000007）；`(status, expires_at)` 超时关闭扫描（跨租户系统任务） |
| order_items | — | `(tenant_id, order_id)` |
| inventory_reservations | `(tenant_id, order_item_id)` | `(tenant_id, order_id)`；`(tenant_id, product_id, status)` 库存对账 |
| order_status_logs | — | `(tenant_id, order_id, created_at)` |
| payments | `(payment_no)`、`(channel, channel_txn_id)` | `(tenant_id, order_id)`；`(status, created_at)` 支付过期扫描 |
| refunds | `(refund_no)`、`(tenant_id, idempotency_key)` | `(tenant_id, payment_id)`、`(status, next_attempt_at)` 退款执行扫描（迁移 000008） |
| payment_callbacks | `(channel, channel_txn_id, kind)` | `(ref_no)`；`(result, received_at)` 对账扫描被拒回调（迁移 000007） |
| reconciliation_issues | — | `(run_id)`；`(tenant_id, status)` |

说明：

- `orders (status, expires_at)`、`payments (status, created_at)` 和 `refunds (status, next_attempt_at)` 是系统任务使用的跨租户索引。扫描后逐条恢复租户上下文，见 ADR 0001。
- `payments.channel_txn_id` 在发起时可为空，MySQL 唯一索引允许多个 NULL。

## 4. 暂不建的表（按版本引入）

| 表 | 引入版本 | 用途 |
|---|---|---|
| `outbox_events` | V0.4 | 状态迁移与事件同事务写入，worker 投递 RabbitMQ |
| `mq_consumed_messages` | V0.4 | 消费端幂等（`(consumer, message_id)` 唯一） |
| `inventory_adjustments` | 按需 | 人工入库 / 盘点流水，满足库存守恒对账 |
| 独立 schema / 分库 | V1.0 | 数据归属与服务拆分阶段再评估（届时新 ADR） |
