# 0006. 校验 JWT 后按租户选择灰度后端

- 状态：已接受
- 日期：2026-12-13
- 相关：[Issue #46](https://github.com/EthanChenLabs/reliable-trade/issues/46)、[ADR 0005](0005-gateway-api-traefik.md)

## 决策

`HTTPRoute server` 保留同一个公网入口和根规则。按请求权重分流时，Traefik 直接转发到 `server-stable` 和 `server-canary`。启用租户模式时，根规则将 100% 的请求转发给 `tenant-router` ClusterIP Service，由代理验证 `Authorization: Bearer` 的 HS256 签名、有效期与声明后，再选择两组业务后端之一。

代理复用应用校验器，仅按通过校验的 `tid` 决策，并从出站请求删除 `X-Tenant-ID`。业务服务仍验证转发的 JWT，并按同一个租户声明建立数据访问上下文。代理从 `trade-secrets` 读取与业务服务相同的 JWT 密钥，属于同一信任边界，无需访问业务数据库、MQ 或 Kubernetes API。缺失、无效或重复的 Authorization 走 stable。正常登录与模拟渠道回调也走 stable，由业务服务处理。

## 分流策略

- `allowlist` 将指定租户送到 canary，其余租户走 stable。
- `hash` 将 `tid` 编码为 8 字节大端整数，取 SHA-256 的前 8 字节解释为大端整数并模 100。桶号低于比例时走 canary。同一策略下同一租户固定在同一版本，增加比例时保留原有 canary 租户。比例表示租户桶比例，实际请求量取决于各租户负载。
- 两种租户策略都使用固定分流。需要按请求权重分流时，`canary.sh weight N` 切回 Traefik。Argo Rollouts 接管发布时需要保留这个模式切换和中止语义（#48）。

## 切换与中止

首次启用租户模式前等待两个代理副本就绪。更改活跃策略时先将入口切回 stable，更新代理并等就绪后再启用，避免滚动更新时同一租户落到两个版本。

中止通过一次 HTTPRoute 更新移除代理后端并设置 stable 100、canary 0。等待网关确认当前路由版本，再等在途请求结束后缩容 canary。拿不到发布锁时仍先切流，保留 canary 副本。路由更新校验 Kubernetes `resourceVersion`，中止会推进版本号，即使路由已经归零，已持有旧路由快照的操作也无法重新启用 canary。

## 操作与验收

运行步骤见 [K3s 网关与 canary](../../deploy/k8s/README.md#网关与-canary)。验证两个有效令牌反复访问时后端固定，添加、重复或修改 `X-Tenant-ID` 后仍由 JWT 决定后端。使用无效令牌或无令牌时走 stable。中止后用中止前命中 canary 的同一白名单令牌再次访问，确认由 stable 响应。

2026-12-13 在一次性 K3s `v1.35.11+k3s1` 和 Traefik `3.7.19` 中，经真实网关访问仅返回版本标识的测试后端。50/50 权重、白名单和 30% 哈希策略均通过。普通中止后白名单流量回到 stable，canary 缩到 0；发布锁被占用时同样完成回切，canary 保持 1 个副本。
