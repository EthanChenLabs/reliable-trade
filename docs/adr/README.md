# 架构决策记录（ADR）

记录影响结构、难以撤销或需要向读者解释"为什么"的决策。格式参考 Michael Nygard 的 ADR 模板。

## 约定

- 文件名：`NNNN-短横线标题.md`，编号递增，不复用。
- 状态：`提议` → `已接受` → （`已废弃` / `被 NNNN 取代`）。已接受的 ADR 不改写结论，改变决策时新建 ADR 并互相链接。
- 新建时复制 [template.md](template.md)。

## 身份认证提议

- [0004. 注册和登录时按租户编码解析身份](0004-tenant-login.md)（提议，2026-12-11）

## 索引

| 编号 | 标题 | 状态 | 日期 |
|---|---|---|---|
| [0001](0001-shared-table-multi-tenancy.md) | 多租户采用共享库共享表 + tenant_id | 已接受 | 2026-12-11 |
| [0002](0002-modular-monolith-mysql-rabbitmq.md) | 第一阶段采用模块化单体 + MySQL + RabbitMQ | 已接受 | 2026-12-11 |
| [0003](0003-refund-execution.md) | 模拟退款的领取与回调幂等 | 提议 | 2026-12-11 |
| [0005](0005-gateway-api-traefik.md) | 网关采用 Gateway API（HTTPRoute），由 K3s 自带 Traefik 实现 | 提议 | 2026-12-13 |
| [0006](0006-tenant-canary-routing.md) | 校验 JWT 后按租户选择灰度后端 | 已接受 | 2026-12-13 |
| [0007](0007-v1-service-splitting.md) | V1.0 服务拆分顺序、gRPC 契约与跨服务一致性方案 | 提议 | 2026-12-20 |
