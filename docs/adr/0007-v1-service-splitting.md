# 0007. V1.0 服务拆分顺序、gRPC 契约与跨服务一致性方案

- 状态：提议
- 日期：2026-12-20
- 相关：[ADR 0002](0002-modular-monolith-mysql-rabbitmq.md)、[开发计划与 V1.0 里程碑](../development-plan.md)、[路线图 §04](../reliable-trade-plan.md)

## 背景

V0.1–V0.5 以模块化单体完成了交易一致性、灰度发布、Redis 降级、Outbox/RabbitMQ 可靠消息、MySQL PITR、压测容量评估与复合故障注入验证。按 [ADR 0002](0002-modular-monolith-mysql-rabbitmq.md) 后续约定，进入 V1.0 服务拆分阶段时，必须先明确四个不可逆或高成本的架构决策：

1. **先拆哪个服务、按什么顺序拆**；
2. **服务间通信协议与服务发现方式**；
3. **本地事务拆分后的跨服务一致性如何保证**；
4. **如何演示从旧单体到独立服务的平滑迁移与可回退能力**。

约束不变：个人可维护、4 核 8G 单节点 K3s / Compose 可复现、不牺牲交易正确性与可对账性。

## 决策

### 1. 拆分顺序：先 `inventory-svc`，再 `payment-svc`；`user` 暂不独立拆分

| 顺序 | 目标服务 | 归属表 | 选择理由 |
| --- | --- | --- | --- |
| 第 1 步（M2–M4） | `inventory-svc` | `products`、`inventories`、`inventory_reservations` | 数据边界最清晰，几乎不反向依赖其他模块；同时承载高频只读查询（带 Redis 缓存）与高频热点行锁写入（V0.5 压测已证实库存行锁是系统第一瓶颈），最能体现独立扩缩容与数据归属拆分价值 |
| 第 2 步（M5） | `payment-svc` | `payments`、`refunds`、`payment_callbacks` | 封装外部支付渠道签名验签、回调去重与退款重试；与 `order` 之间天然适合「同步创建支付 + 异步 Outbox/RabbitMQ 通知结果」 |
| 保留在单体 / 边缘 | `user` + `order` | `tenants`、`users`、`orders`、`order_items`、`order_status_logs`、`outbox_events` | `user` 仅做注册登录与 JWT 签发（交易请求靠无状态 JWT 验签），单拆收益低；`order` 作为核心编排者保留对外交易入口 |

### 2. 服务间通信：原生 gRPC（Protobuf v3）+ Kubernetes Service DNS

- 同步调用（如 `order` → `inventory-svc` 的 `GetProductsBySKU`、`Reserve`）统一使用 **gRPC + Protobuf**，契约沉淀在 `api/proto/<service>/v1/`，采用只增不删的向后兼容演进规则。
- 每个 gRPC 请求必须显式传递 `tenant_id`（Metadata + Request 字段双重校验，保持 ADR 0001 租户隔离约束）、`request_id` 与幂等键（`idempotency_key` / `order_no`）。
- 统一配置调用超时、仅对幂等操作做有限次退避重试，并导出 `rt_grpc_requests_total`、`rt_grpc_duration_seconds` 指标与标准 gRPC Health Checking Protocol。
- 服务发现直接使用 Kubernetes Service DNS（本地 Compose 使用服务名），不引入 Consul/Nacos/Etcd 或 Istio Service Mesh。

### 3. 跨服务一致性：幂等 RPC + Saga 补偿 + Outbox 最终一致 + 跨库对账

拆库后不再共享单个 MySQL 本地事务，采用**分层一致性**代替分布式事务框架：

1. **下单预占（同步 Saga + 失败补偿）**：
   - `order` 先生成稳定 `order_no`，调用 `inventory-svc.Reserve(tenant_id, order_no, lines)`（`inventory-svc` 按 `(tenant_id, order_no)` 持久化幂等预占）；
   - `order` 在自己库内提交订单创建事务；若订单事务失败或提交前崩溃，立即异步/同步调用幂等 `Release(tenant_id, order_no)` 释放预占；
   - `inventory-svc` 配合预占超期回查（核对 `order` 是否存在或已终态）清理极端崩溃下的孤儿预占。
2. **确认、释放与回补（Outbox + RabbitMQ 最终一致）**：
   - 支付成功、取消订单、超时关单、退款成功后，`order` 在本地事务内写入 `outbox_events`，经 V0.4 已验证的 RabbitMQ 可靠投递链路驱动 `inventory-svc` 执行幂等 `Confirm` / `Release` / `Restock`。
3. **跨库对账兜底**：
   - 扩展 `cmd/reconcile` 同时读取订单库、库存库与支付库，继续以 `ERROR 0 / WARN 0` 作为所有迁移和故障演练的最终验收门槛。

### 4. 平滑迁移策略：绞杀者模式（Strangler Fig）+ 双模式开关

- 在 `order` 内抽象 `InventoryClient` / `PaymentClient` 接口，保留 `in-process`（旧单体）与 `grpc`（新独立服务）两种实现，通过版本化 ConfigMap 配置切换。
- 数据拆分遵循「双库建表 → 快照与增量回填 → 双写 Shadow Diff 零差异 → 读切新库 → 写切新库 → 延后清理旧表」，任一步骤异常均可无损回切单体模式。

## 备选方案

| 方案 | 优点 | 缺点 / 不选原因 |
| --- | --- | --- |
| **gRPC + Saga/Outbox + 跨库对账（选定）** | 契约强类型、贴近主流生产实践、直接复用 V0.4 Outbox/MQ 与对账基础设施、4 核 8G 轻量可运行 | 需要显式处理孤儿预占补偿与最终一致窗口 |
| 引入 Seata / XA / 2PC 分布式事务 | 对业务代码透明，近似强一致 | 协调器复杂度高、持锁时间长、热点 SKU 吞吐会进一步恶化，且难以演示故障补偿与对账价值 |
| 全部服务间通信用 REST/JSON 代替 gRPC | 调试直观、无 Protobuf 生成步骤 | 契约约束弱，无法落实计划 §02 / §04 明确的 gRPC 演练目标 |
| 一次性把 4 个模块全部拆成 4 个独立服务 | 架构图看起来最“彻底” | 迁移风险不可控，且 `user` 拆出收益极低，违背渐进式演进原则 |
| 接入 Kratos 全家桶 + Service Mesh | 生态完整 | 在 4 核 8G 单节点实验环境中引入过多与“交易可靠性”无关的框架复杂度 |

## 后果

正面：

- 延续 V0.4–V0.5 的 Outbox、幂等、对账、混沌测试与版本化回滚体系，架构演进平滑连续。
- 先拆 `inventory-svc` 既验证独立数据归属，又直面单热点库存锁的真实业务边界。
- 双模式开关让“旧系统平滑迁移与回切”本身成为可复现、可回滚的工程演练。

负面与风险：

- 下单到库存确认从强一致变为“预占同步强一致 + 确认/释放异步最终一致”，必须补齐孤儿预占超时回收与跨库对账校验。
- 引入 Protobuf 代码生成与独立服务部署清单，CI 需同步校验 `.proto` 生成一致性与多服务启停。

后续跟进：

- M1 落地模块边界静态检查并经评审后，将本文状态更新为 `已接受`，同步在 [ADR 0002](0002-modular-monolith-mysql-rabbitmq.md) 补充指向本文的演进链接。
- M2–M6 按 [docs/development-plan.md](../development-plan.md) 逐阶段拆分 GitHub Issues 并附实测演练报告。
