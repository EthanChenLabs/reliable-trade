# 单节点 K3s 实验环境

在仓库根目录运行下列 Bash 命令。需要 Linux amd64 节点、Kubernetes 1.35+、默认 StorageClass（例如 K3s 的 local-path）、集群 DNS、kubectl、Bash 和 OpenSSL。建议 4 核 8 GiB，为滚动更新预留额外一个 Pod。三个中间件各只有一个副本，仅供本地实验。

部署前确认 `kubectl config current-context` 指向实验集群。脚本默认使用当前上下文和 `reliable-trade` 命名空间，可通过 `KUBE_CONTEXT` 和 `NAMESPACE` 覆盖。使用独立的命名空间，避免与已有服务重名。

## 选择镜像来源

### 使用 GHCR 已发布镜像

先在 `reliable-trade` 命名空间下配置名为 `ghcr` 的镜像拉取凭据。下面的示例在 Bash 中读取有 `read:packages` 权限的 GitHub 经典令牌，凭据不写入仓库。Docker Desktop 的登录状态不会自动传给 K3s。

```bash
kubectl create namespace reliable-trade --dry-run=client -o yaml | kubectl apply -f -
read -rp 'GitHub 用户名: ' gh_user
read -rsp 'GitHub Token: ' gh_token
echo
auth=$(printf '%s:%s' "$gh_user" "$gh_token" | base64 | tr -d '\n')
unset gh_token
kubectl -n reliable-trade create -f - <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: ghcr
type: kubernetes.io/dockerconfigjson
stringData:
  .dockerconfigjson: '{"auths":{"ghcr.io":{"auth":"$auth"}}}'
EOF
unset auth
```

切换到包含 worker 探针且已发布的 main 提交，然后执行一条命令。默认使用当前提交的完整 SHA。也可以指定完整镜像引用，包括 `@sha256:…`。应用清单中的 `:dev` 是渲染占位符，请通过脚本部署。

```bash
bash deploy/k8s/deploy.sh
```

### 在发布前使用本地镜像

旧版本（包括 `3603338`）不支持 worker 的 `-health-addr` 参数。可在安装了 Docker 和 K3s 的同一台机器上构建并导入本地镜像。每次修改源码后请换用新标签，避免 `IfNotPresent` 复用旧镜像。此路径不需要 GHCR 凭据。

```bash
version=local-$(git rev-parse --short HEAD)
docker build --platform linux/amd64 --provenance=false --build-arg VERSION="$version" -t "reliable-trade:$version" .
docker save "reliable-trade:$version" | sudo k3s ctr images import -
IMAGE="reliable-trade:$version" bash deploy/k8s/deploy.sh
```

## 部署顺序与验收

1. 首次启动根据 `secret.example.yaml` 为每个字段独立生成 32 字节随机值。重复部署保留现有 Secret。自备 Secret 时，使用相同字段名以及适合 DSN 和 URL 的十六进制值。保留数据库卷时不要删除或单独替换密码。
2. 创建 MySQL、Redis、RabbitMQ 的 StatefulSet 和内部 Service。三个 PVC 分别申请 2 GiB、1 GiB 和 1 GiB。等待全部就绪。
3. 为本次发布创建独立的 `trade-migrate-*` Job，运行 `/app/migrate up`。失败或超时立即退出，保留现有应用版本。Job 保留一天，失败时检查日志和数据库状态后再重试。
4. 应用 ClusterIP Service，依次滚动更新两个 server 副本、一个 worker 副本。二者均使用 `maxUnavailable: 0`、`maxSurge: 1`。不要并行执行两次发布。

配置按内容命名：脚本把 `config.yaml` 的内容存为不可变 ConfigMap `trade-config-<hash>`（在第 3 步迁移之前创建，迁移 Job 也加载它），再把 Pod 模板中的占位名 `trade-config` 替换为该名称。修改配置会产生新名称并触发滚动更新；旧 ReplicaSet 一直引用旧配置，发布失败时旧 Pod 重启也不会读到新配置。不再引用的配置在发布成功后按 [Runbook](../../docs/runbooks/rollback.md) 的规则回收。不要直接 `kubectl edit` 这些 ConfigMap（它们是不可变的），改 `config.yaml` 后重新发布。

```bash
kubectl -n reliable-trade get deploy,sts,pod,job,pvc
kubectl -n reliable-trade logs deployment/worker --tail=10
kubectl -n reliable-trade port-forward service/server 18080:8080
```

在另一个终端执行以下命令。检查 `version` 与构建版本一致，且就绪检查中的三个依赖均为 `ok`。端口 18080 与本地 Compose 的 8080 可同时使用。

```bash
curl -fsS http://127.0.0.1:18080/healthz
curl -fsS http://127.0.0.1:18080/readyz
```

server 监听 8080，指标在独立端口 9090（`/metrics`，未加入 Service）。worker 仅在传入 `-health-addr=:8081` 时开启探针端口（同时提供 `/metrics`），不提供业务路由或外部 Service。指标清单见 [docs/architecture/metrics.md](../../docs/architecture/metrics.md)。集群内 Prometheus（抓取、按版本的灰度阈值规则、可选 Grafana 看板）用 `kubectl apply -k deploy/k8s/observability` 部署，见 [Runbook：Prometheus 与灰度阈值](../../docs/runbooks/prometheus.md)。两个进程的 startup 和 liveness 均检查 `/healthz`，readiness 使用 `/readyz` 检查三个依赖。readiness 不控制 worker 的任务调度。

终止宽限期为 35 秒，覆盖 kubelet 执行的 [preStop sleep](https://kubernetes.io/docs/concepts/containers/container-lifecycle-hooks/) 3 秒、server 摘流 3 秒和应用关闭超时 20 秒。无需在 distroless 镜像中安装 shell。

worker 收到 SIGTERM 后 `/readyz` 返回 503，`/healthz` 保持 200 直到当前批次完成；超过关闭超时会取消在途事务并再等最多 5 秒让其回滚，合计 28 秒，仍在宽限期内。server 未就绪（依赖失败或摘流中）时响应带 `Connection: close`，让 keep-alive 客户端换到其他副本。修改 `RT_APP_SHUTDOWN_TIMEOUT` 或 `RT_APP_DRAIN_DELAY` 时同步调整 `terminationGracePeriodSeconds`。演练结果见 [docs/reports/2026-12-12-graceful-shutdown-probes.md](../../docs/reports/2026-12-12-graceful-shutdown-probes.md)。

## 网关与 canary

入口是 Gateway API 的 `Gateway trade-gateway` + `HTTPRoute server`，由 K3s 自带的 Traefik 实现，按权重把请求分给 `server-stable` 与 `server-canary` 两组 Service。选型理由见 [ADR 0005](../../docs/adr/0005-gateway-api-traefik.md)。

**一次性启用**（集群级，K3s 已自带 Gateway API CRD）：

```bash
kubectl apply -f deploy/k8s/gateway/k3s-traefik-gateway-api.yaml
kubectl wait --for=condition=Accepted gatewayclass/traefik --timeout=180s
```

之后运行 `deploy.sh` 会创建 Gateway 和路由（初始权重 stable 100 / canary 0）。没有 GatewayClass `traefik` 时脚本跳过网关并提示，其他步骤不受影响；用其他实现时设 `GATEWAY_CLASS`。Gateway 监听 Traefik 的 web 入口，经 K3s 的 `traefik` LoadBalancer Service 暴露在节点 80 端口：

```bash
curl -fsS http://<节点 IP>/healthz          # version 字段显示命中的版本
```

**灰度流程**（`scripts/canary.sh`，在目标版本的代码目录里运行）：

```bash
scripts/canary.sh start ghcr.io/ethanchenlabs/reliable-trade:<新版本>   # 迁移 + 部署 server-canary，权重保持 0
scripts/canary.sh weight 10        # stable 90 / canary 10，可多次调整
scripts/canary.sh status
scripts/canary.sh abort            # 全部流量切回 stable，等待 10 秒后把 canary 缩到 0
scripts/canary.sh promote          # 升级 stable 与 worker，切回 stable 后把 canary 缩到 0
```

- stable 始终保持 2 个副本，canary 默认 1 个（`CANARY_REPLICAS`），所以中止时 stable 能立即接回全部流量。canary 权重超过 50% 时单个 canary 副本承担的请求多于每个 stable 副本，按需增加 `CANARY_REPLICAS`。
- 分流策略是运行时状态，重复运行 `deploy.sh` 会保留当前设置。`canary.sh` 与 `upgrade.sh`/`rollback.sh` 共用发布锁；`abort` 拿不到锁时仍会把全部流量切回 stable，保留 canary 副本。
- 灰度期间只部署 canary server，worker 保持 stable 版本，晋升时在 server 之后滚动更新。两个版本共用 MySQL、Redis 和 RabbitMQ，新版本的迁移必须是 Expand 型。回调路由和 worker 交接见[灰度期间的新旧版本共存](../../docs/runbooks/rollback.md#灰度期间的新旧版本共存)。
- Service `server` 只选中 stable，供集群内访问（演示 Job、port-forward）。

### 按租户固定分流

启动 canary 后，任选一种固定分流策略。白名单使用租户的数值 ID（JWT 的 `tid`），哈希模式按租户桶比例选择 canary。

```bash
scripts/canary.sh tenant allowlist 1,2
scripts/canary.sh tenant hash 20
scripts/canary.sh status
```

租户路由代理先校验 JWT，再选择 stable 或 canary。无有效 JWT 的请求走 stable。代理随应用镜像交付，默认使用 canary 镜像。canary 使用旧版镜像时，用 `TENANT_ROUTER_IMAGE` 指定包含 `/app/tenant-router` 的镜像。轮换 JWT 密钥后，重新执行当前 `tenant` 命令更新代理。部署和信任边界见 [ADR 0006](../../docs/adr/0006-tenant-canary-routing.md)。

验证时给两个租户分别登录，使用返回的令牌从网关访问 `/healthz`，比较 `version`。用同一个令牌重复请求，并分别添加或修改 `X-Tenant-ID` 请求头，版本应保持一致。省略令牌或使用无效令牌时应返回 stable 的版本。执行 `scripts/canary.sh abort` 后，用刚才命中 canary 的白名单令牌再访问，应返回 stable 的版本。`weight N` 随时可以切回按请求权重分流。

## 升级与回滚

使用自动灰度的集群见 [Argo Rollouts Runbook](../../docs/runbooks/argo-rollouts.md)。

首次安装之后，用 `scripts/upgrade.sh [IMAGE]` 升级、`scripts/rollback.sh` 回滚。两个脚本在 `deploy.sh` 外加了发布锁、发布记录（镜像 + 配置名与内容 + 迁移版本）和发布后对账 Job（`reconcile.yaml`）。回滚只回退镜像与配置，数据库迁移不回退。步骤、验证点和迁移兼容规则见 [Runbook：升级与回滚](../../docs/runbooks/rollback.md)。

保留数据、暂停应用时执行 `kubectl -n reliable-trade scale deployment/server deployment/worker --replicas=0`。再次运行部署脚本恢复。删除命名空间会一并删除 Secret 和 PVC，可能导致实验数据永久丢失。
