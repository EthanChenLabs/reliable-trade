# 0005. 网关采用 Gateway API（HTTPRoute），由 K3s 自带 Traefik 实现

- 状态：提议
- 日期：2026-12-13
- 相关：计划 §05；#45（本决策）、#46（租户固定分流）、#48（Argo Rollouts）；[0001](0001-shared-table-multi-tenancy.md)、[0004](0004-tenant-login.md)

## 背景

V0.3 要让 stable 与 canary 两个版本同时在线，由网关按权重分流（#45），之后在此基础上做两件事：

- **#46 按租户固定分流**：某个租户的请求固定落到 stable 或 canary。租户身份必须来自已验证的 JWT（ADR 0001），不能信任客户端自报。
- **#48 Argo Rollouts**：由 Rollouts 控制器按步骤调整权重、按指标自动中止。它需要一个受支持的流量路由器。

约束：单节点 K3s 实验环境，尽量不额外安装控制器；方案要能在普通 Kubernetes 上照搬；网关选择以后不想再推倒重来。

候选：K3s 自带的 Traefik（用它自己的 CRD `IngressRoute` / `TraefikService`）、ingress-nginx（canary 注解）、Gateway API（`HTTPRoute`，由某个实现提供，K3s 中可以直接用 Traefik）。

## 决策

我们决定用 **Gateway API 的 `Gateway` + `HTTPRoute`** 描述入口与分流，K3s 上由自带的 **Traefik** 实现（打开其 `kubernetesGateway` provider，GatewayClass `traefik`）。

- 两组 Service：`server-stable`、`server-canary`，分别选中 stable（`app: trade-server`）与 canary（`app: trade-server-canary`）的 Pod，选择器不重叠。
- `HTTPRoute server` 的默认规则把 `/` 按 `backendRefs` 的 `weight` 分到两组 Service，顺序固定为 `[stable, canary]`。权重是运行时状态：部署脚本只在路由不存在时创建，之后由 `scripts/canary.sh weight N` 修改（#48 起改由 Rollouts 控制器修改）。
- stable 在整个灰度过程中保持原副本数，随时能接回 100% 流量；canary 副本数独立设置。

### 与 #46 的配合（方向，细节由 #46 的 ADR 定）

`HTTPRoute` 原生支持按 header 匹配，且精确匹配的规则优先于默认规则。网关本身不校验 JWT，因此计划采用「网关按提示路由，应用校验提示」：

1. 路由提示：在默认规则之前追加 `matches: headers: X-Tenant-ID=<id>` 的规则，指向 `server-canary`（或 stable）。
2. 应用校验：server 中间件在 JWT 验证通过后，若请求带 `X-Tenant-ID`，必须与 JWT 中的租户一致，否则拒绝。这样伪造 header 最多把自己的请求送到另一个版本，不能越权访问其他租户的数据。
3. 未带 header 的请求（包括登录、回调）按默认权重分流。

如果以后需要由网关直接根据 JWT 选择后端，可以在网关前加一个验证 JWT 并写入可信 header 的认证层（Traefik `ForwardAuth` 发生在路由匹配之后，不能直接用于选后端，这一点需要在 #46 中验证）。

### 与 #48 的配合

Argo Rollouts 的 [Gateway API 插件](https://rollouts-plugin-trafficrouter-gatewayapi.readthedocs.io/en/latest/provider-status/) 直接修改 `HTTPRoute` 的权重，并支持 `setHeaderRoute`（按 header 临时插入路由规则），插件文档列出 Traefik 3.7 已测试。届时 Rollouts 接管 `server-stable` / `server-canary` 两个 Service 和这条路由，`canary.sh` 退役或只保留 `status`。K3s v1.35.0 自带 Traefik 3.5.1，接入 #48 时需要确认插件在该版本上的行为，必要时通过 HelmChartConfig 升级 Traefik。

## 备选方案

| 方案 | 优点 | 缺点 |
|---|---|---|
| Gateway API + Traefik（采用） | K3s 自带，不新增组件；标准 API，换实现（Envoy Gateway、NGINX Gateway Fabric、Cilium 等）不改路由清单；Rollouts 插件同时支持权重与 header 路由 | 需要打开 Traefik 的 Gateway API provider（一次性集群配置）；Rollouts 的 Gateway API 支持是插件形式，需单独安装 |
| Traefik 原生 CRD（`TraefikService` 加权） | K3s 开箱即用；Rollouts 有内置 Traefik 集成 | Rollouts 的 Traefik 集成只调权重，不支持 `setHeaderRoute`，#46 的租户固定需要另起一套规则；CRD 绑定 Traefik，迁移到其他网关要重写 |
| ingress-nginx（canary 注解） | 资料多；Rollouts 内置支持 | Kubernetes 社区已于 2026 年 3 月停止维护 ingress-nginx（[公告](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/)）；K3s 需关闭 Traefik 再安装；canary 通过第二个 Ingress 加注解表达，按 header 分流只能有一个 canary |

## 后果

- 正面：权重分流、按 header 分流、未来的 Rollouts 都落在同一个 `HTTPRoute` 上；演练显示权重比例与配置一致，切换权重、中止和晋升时请求零失败（[演练报告](../reports/2026-12-13-gateway-canary-weights.md)）。
- 负面：每个集群需要先启用 Gateway API 的实现（K3s 用 `deploy/k8s/gateway/k3s-traefik-gateway-api.yaml`）；未启用时 `deploy.sh` 跳过网关，只能经集群内 Service 访问。canary 只覆盖 server，worker 与回调的双版本兼容在 #47 处理。
- 跟进：#46 验证 header 路由与应用侧校验；#48 安装 Rollouts 与 Gateway API 插件、把 Deployment 换为 Rollout；生产环境需补 TLS 监听和主机名。
