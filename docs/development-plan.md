# 开发计划与里程碑进度

> 当前基线：`v0.5.0`（`main`） · 顶层蓝图与设计原则见 [reliable-trade-plan.md](reliable-trade-plan.md) · V1.0 拆分决策见 [ADR 0007（提议）](adr/0007-v1-service-splitting.md)

## 1. 已完成里程碑基线（V0.1 – V0.5）

| 阶段 | 核心交付 | 状态 | 关键参考 |
| --- | --- | --- | --- |
| V0.1a / V0.1b | 模块化单体骨架、共享表 `tenant_id` 隔离、状态机、幂等键、模拟支付回调、对账脚本与集成测试 | 已完成 | [ADR 0001](adr/0001-shared-table-multi-tenancy.md) · [ADR 0002](adr/0002-modular-monolith-mysql-rabbitmq.md) |
| V0.2（`v0.2.1`） | GHCR 镜像与安全扫描、K8s 清单、探针与优雅退出、滚动更新与手动回滚、持续交易负载客户端 | 已完成 | [v0.2.1 发布说明](releases/v0.2.1.md) · [升级与回滚手册](runbooks/rollback.md) |
| V0.3 / V0.3+（`v0.3.0`） | Gateway API 权重与租户固定分流、Prometheus 指标与告警、Argo Rollouts 自动推进/中止、中英文 README | 已完成 | [v0.3.0 发布说明](releases/v0.3.0.md) · [Argo Rollouts 手册](runbooks/argo-rollouts.md) |
| V0.4 | Expand/Contract 迁移演练、Redis 熔断降级与非阻塞启动、Outbox + RabbitMQ Publisher Confirm、事务内去重消费、延迟重试与 `devtool mq-replay` 死信重放 | 已完成 | [Redis 恢复手册](runbooks/redis-recovery.md) · [Outbox/MQ 手册](runbooks/outbox-mq.md) |
| V0.5（`v0.5.0`） | MySQL 逻辑备份与 Binlog PITR、多 SKU 压测与 4 核 8G 容量评估、`tests/chaos/` 复合故障注入与双副本切换、统一故障分诊总览手册 | 已完成 | [v0.5.0 发布说明](releases/v0.5.0.md) · [故障分诊总览](runbooks/incident-recovery.md) |

---

## 2. V1.0 目标与约束

按 [reliable-trade-plan.md §04](reliable-trade-plan.md#04-开发路线与发布里程碑) 与 [ADR 0002](adr/0002-modular-monolith-mysql-rabbitmq.md) 约定，V1.0 聚焦**从模块化单体到独立服务的渐进式拆分**，重点演示工程可控性而非微服务数量：

- **可控演进（Strangler Fig）**：每一阶段均保持**单体进程内调用**与 **gRPC 远程调用**双模式可切换，异常时可一键回切单体路径，不接受“停服大重构”。
- **强数据归属**：服务拆分必须伴随表归属收口，拆分后上游服务不得直连下游服务的业务表；跨库一致性靠幂等 RPC + Outbox/Saga 补偿 + 跨库对账证明。
- **可量化代价**：拆分后必须用 `tests/load` 与 `tests/chaos` 对比单体基线（V0.5 `119.3 TPS` / 单热点 `30.4 TPS`），如实记录跨网络跳数引入的延迟与资源开销。
- **明确边界（不做项）**：不引入 Seata/XA/2PC 分布式事务框架、不提前引入 Istio 等 Service Mesh、不引入独立注册中心（服务发现复用 Kubernetes Service DNS）、不推翻现有 REST 对外 API 契约。

---

## 3. V1.0 分阶段实施计划

```mermaid
flowchart LR
    M1["M1 边界门禁 & ADR 0007"] --> M2["M2 拆分 inventory-svc (gRPC)"]
    M2 --> M3["M3 库存数据独立与双写迁移"]
    M3 --> M4["M4 跨服务一致性与混沌验收"]
    M4 --> M5["M5 拆分 payment-svc & 平滑迁移演示"]
    M5 --> M6["M6 性能对比、文档收口 & v1.0.0"]
```

| 阶段 | 主题 | 核心交付物 | 退出条件（验收门槛） | 状态 |
| --- | --- | --- | --- | --- |
| **M1** | 模块边界门禁与拆分蓝图 | 1. 评审并定稿 [ADR 0007](adr/0007-v1-service-splitting.md)<br/>2. 落地 Go 模块导入边界静态检查并接入 CI<br/>3. 抽离 `order` 依赖 `inventory` 的客户端接口，移除跨模块直接传 `*gorm.DB` 的隐式耦合准备 | CI 强制拦截跨模块非法 import 与跨表访问；`ADR 0007` 状态转为 `已接受` | 进行中（草案已起草） |
| **M2** | 拆分首个独立服务 `inventory-svc` | 1. 定义 `api/proto/inventory/v1/inventory.proto`（`GetStock`、`GetProductsBySKU`、`Reserve`、`Confirm`、`Release`、`Restock`，全接口显式携带 `tenant_id` 与幂等键）<br/>2. 新增 `cmd/inventory-svc`、K8s Deployment/Service、gRPC 健康检查与 `rt_grpc_*` 指标<br/>3. `order` 通过配置支持 `in-process` / `grpc` 双模式切换 | 单体与 gRPC 双模式均通过全部单元与集成测试；可按配置热切或灰度切换，`/metrics` 可观测 RPC 耗时与错误码 | 未开始 |
| **M3** | 数据归属拆分与在线迁移 | 1. 为 `inventory-svc` 建立独立 schema / 实例（`products`、`inventories`、`inventory_reservations`）<br/>2. 演练「双库建表 → 历史快照与增量回填 → 双写一致性比对（Shadow Diff）→ 切读 → 切写 → 停止旧库写入」<br/>3. 扩展 `cmd/reconcile` 支持双数据源（订单库 + 库存库）跨库对账 | 持续交易下完成在线切库，Shadow Diff 差异为 0；断开单体对库存表的写权限后交易与对账 `ERROR 0 / WARN 0`，附迁移报告 | 未开始 |
| **M4** | 跨服务一致性与故障注入 | 1. 下单链路改为 Saga/TCC 风格幂等编排（预占成功但订单事务失败时触发幂等 `Release` 补偿；支付确认后通过 Outbox 异步驱动 `Confirm`，超时关单/退款通过 Outbox 驱动 `Release`/`Restock`）<br/>2. 扩展 `tests/chaos/` 注入 gRPC 超时、提交后丢响应、`inventory-svc` 重启与网络分区 | 故障注入下无超卖、无孤儿预占（超期预占可自动回收或补偿）；跨库对账 `ERROR 0 / WARN 0`，附演练报告 | 未开始 |
| **M5** | 拆分 `payment-svc` 与旧系统迁移演示 | 1. 拆出 `cmd/payment-svc` 独立承接 `payments`、`refunds`、`payment_callbacks` 与模拟渠道回调入口，经 gRPC + Outbox/RabbitMQ 与 `order` 协作<br/>2. 编写端到端「旧单体 → 双模式灰度切流 → 独立微服务 → 异常一键回切单体」可复现迁移演示脚本与 Runbook | 迁移与回切演练期间持续交易零丢失、零重复扣款，跨库对账 `ERROR 0 / WARN 0` | 未开始 |
| **M6** | 压测对比、文档完备与 `v1.0.0` 发布 | 1. 使用 `tests/load` 对比单体（V0.5 基线）与拆服务后的吞吐、P99 与资源占用<br/>2. 全面更新架构图、中英文 README、Runbook、故障分诊总览与 `docs/releases/v1.0.0.md`<br/>3. 扩展 CI 镜像构建与 `v1.x` 标签发布流程 | 压测对比报告、全量 CI、安全扫描与端到端迁移演练全部通过；发布 `v1.0.0` 稳定里程碑 | 未开始 |

---

## 4. 建议拆分的 V1.0 GitHub Issues 清单

按 [CONTRIBUTING.md](../CONTRIBUTING.md)「一项任务一个分支 → PR → `Closes #N`」节奏，建议在 GitHub 创建 `V1.0` Milestone 并依次拆分为以下 Issue：

- [ ] **M1-1**：定稿 ADR 0007 并在 CI 接入模块边界 import 静态检查（禁止跨模块越权依赖）
- [ ] **M2-1**：定义 `inventory/v1` Protobuf 契约、幂等语义与错误码映射
- [ ] **M2-2**：实现 `cmd/inventory-svc`（gRPC 服务、拦截器、健康检查、Prometheus 指标、K8s 清单）
- [ ] **M2-3**：在 `order` 模块接入 `InventoryClient` 双模式切换（`in-process` / `grpc`）及集成测试
- [ ] **M3-1**：扩展 `cmd/reconcile` 支持订单库与库存库双 DSN 跨库对账
- [ ] **M3-2**：实施库存表独立归属的在线双写迁移演练与报告（含 Shadow Diff 与切库步骤）
- [ ] **M4-1**：落地订单 ↔ 库存跨服务 Saga/Outbox 补偿链路与孤儿预占回收机制
- [ ] **M4-2**：扩展 `tests/chaos/` 覆盖 gRPC 超时、提交后丢包与 `inventory-svc` 宕机自愈演练
- [ ] **M5-1**：拆分 `cmd/payment-svc`（支付/退款独立库归属、回调入口迁移、gRPC + MQ 协作）
- [ ] **M5-2**：编写「旧单体到微服务平滑迁移与回切」一键演示脚本、Runbook 与演练报告
- [ ] **M6-1**：V1.0 vs V0.5 性能/资源开销对比压测报告
- [ ] **M6-2**：`v1.0.0` 发布收尾（CI `v1.*` 标签、中英文文档更新与 `docs/releases/v1.0.0.md`）

---

## 5. 关键风险与缓解

| 风险 | 影响 | 缓解策略 |
| --- | --- | --- |
| 拆出 `inventory-svc` 后失去单库本地事务，下单预占成功但写订单失败留下“孤儿预占” | 库存被永久锁死、可售库存漂移 | 1. 同步失败立即发起幂等 `Release` 补偿；2. `inventory_reservations` 增加预占过期扫描/回查订单状态兜底；3. 跨库 `cmd/reconcile` 兜底审计 |
| gRPC 调用超时重试导致重复预扣库存 | 超卖或重复预占 | `Reserve` 以 `(tenant_id, order_no)` 或 `(tenant_id, idempotency_key)` 持久化幂等结果，重复调用返回首次预占结果 |
| 拆分后跨网络跳数增加导致延迟上升与 4 核 8G 资源吃紧 | 吞吐下降或 Pod OOM | 保持共享基础镜像与精简多入口二进制；仅拆核心有界上下文（`inventory`、`payment`），不为拆而拆；在 M6 实测对比并给出明确资源预算 |
| 迁移过程中发现跨服务 bug 无法回滚 | 影响演示稳定性 | M2–M5 全程保留双模式开关与 Expand-only 迁移，双写校验未归零前不停止旧路径，确保随时可回切 |
