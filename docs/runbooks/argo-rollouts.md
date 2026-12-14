# Argo Rollouts 自动灰度

Argo Rollouts 管理 server 的 ReplicaSet、`server` 与 `server-canary` 的版本选择器，以及 `HTTPRoute server` 的公开权重。server 的容器、探针和摘流配置沿用 `deploy/k8s/server.yaml`。worker 继续使用一个 Deployment，待 server 晋升后再更新。

## 安装

在已有应用、Gateway API 和 Traefik 网关的实验集群安装 Argo Rollouts `v1.11.0`，并将同版本的 `kubectl-argo-rollouts` 放入 `PATH`。仓库的控制器配置使用 Gateway API 流量插件 `v0.18.0` 的 Linux amd64 构建。 [Argo Rollouts 发布页](https://github.com/argoproj/argo-rollouts/releases/tag/v1.11.0) · [Gateway API 插件安装](https://rollouts-plugin-trafficrouter-gatewayapi.readthedocs.io/en/latest/installation/)

```bash
kubectl create namespace argo-rollouts
kubectl -n argo-rollouts apply --server-side \
  -f https://github.com/argoproj/argo-rollouts/releases/download/v1.11.0/install.yaml
kubectl apply -f deploy/k8s/rollouts/controller.yaml
kubectl -n argo-rollouts patch deployment/argo-rollouts \
  --type=strategic --patch-file deploy/k8s/rollouts/controller.patch.yaml
kubectl -n argo-rollouts rollout status deployment/argo-rollouts --timeout=15m

export NAMESPACE=reliable-trade
kubectl -n "$NAMESPACE" apply -k deploy/k8s/observability
scripts/upgrade.sh --enable-rollouts
```

已有 `argo-rollouts-config` 的集群应将 Gateway API 插件条目合并到原配置。初始化命令在应用命名空间授权控制器仅对 `HTTPRoute server` 执行 `get/update/patch`。先中止原有手动灰度。初始化使用当前稳定镜像和版本化配置启动 Rollout，确认就绪后把原 server Deployment 缩到 0。首次交接期间需要同时容纳旧、新两组 server 副本。安装后使用本手册的发布入口管理该命名空间。

单节点的起始预算为控制器 `100m CPU / 128Mi` 请求，插件与控制器共用容器资源。启动探针给首次插件下载和校验留出 15 分钟。公开灰度保留 2 个 stable 副本，根据比例逐步扩到最多 2 个 canary 副本。内部验证可额外启用 2 个租户代理副本，每个请求 `50m CPU / 32Mi`；进入公开灰度前代理缩到 0。

## 发布

将 `NEW_IMAGE` 设为包含 `/app/tenant-router` 的目标镜像。

```bash
scripts/upgrade.sh "$NEW_IMAGE"
scripts/canary.sh status
scripts/canary.sh tenant allowlist 1,2
kubectl -n "$NAMESPACE" port-forward service/tenant-router 18081:8080
# 内部验证结束后关掉 port-forward，再开始公开灰度
scripts/canary.sh promote
scripts/canary.sh status
# Rollout 显示 Healthy 后保存发布记录、升级 worker 并对账
scripts/upgrade.sh --finish
```

`upgrade.sh` 先记录当前镜像、配置和 Rollout 修订号，再执行迁移并提交新的 Rollout。初始 canary 在公开权重 0% 时暂停。`tenant allowlist` 或 `tenant hash` 启动内部代理，仍按已校验 JWT 的 `tid` 选择版本。内部代理使用 ClusterIP，操作员经 `port-forward` 验证；公开网关仍由 Argo 控制。`promote` 仅在这个内部暂停点开放，关闭内部代理后启动 `5% → 20% → 50% → 100%`，每级等待分析通过。自动推进期间 worker 保留旧版，`--finish` 在最终 Healthy 后更新 worker、保存发布记录并对账。发布锁继续保护脚本对版本、配置与 worker 的修改。

## 分析与止损

Prometheus 按 ReplicaSet 哈希确认 stable/canary，即使重发同一应用版本或使用镜像摘要，两个修订也分别计数。每级先采集完整的 5 分钟窗口，默认每 30 秒测量一次，最多 25 次。成功需要至少 100 个请求、30 笔下单、可用的稳定版基线，以及连续 5 次通过。缺样本、缺基线或无效指标会停在当前档位；达到不确定预算后暂停待确认。100% 档从过去 30 分钟取该 stable 修订最后一份满足样本门槛的基线。

任一指标越线记为一次失败。阈值为 5xx 大于 1%、P99 大于稳定版两倍且超过 50ms、下单成功率低于稳定版 1 个百分点。累计第 5 次失败会中止；连续无法查询指标也会停止发布。使用 `kubectl -n "$NAMESPACE" get analysisruns` 检查原因。 [Argo Rollouts 分析规则](https://argo-rollouts.readthedocs.io/en/stable/features/analysis/)

通过对账或渠道记录确认金额错误或重复扣款时，立即运行 `scripts/canary.sh abort`。

- `scripts/canary.sh abort` 让 Argo 将公开权重切回 stable，确认网关接受后关闭内部代理。Argo 等待 30 秒再缩容失败 revision。
- `scripts/rollback.sh` 根据发布记录选择旧镜像和配置。可匹配到旧 ReplicaSet 时用 Argo `undo`；历史已回收时从记录重建配置并恢复镜像。显式回滚恢复指定版本并跳过公开灰度步骤。数据库迁移保留，server 可用后回退 worker 并对账。
- 分析因缺样本暂停时，用 `status` 确认原因。回滚到上一条稳定发布记录，补足持续负载后重新发起灰度。`canary.sh promote` 只推进内部验证暂停点。

## 验证记录

2026-12-13 在隔离的 K3s `v1.35.11+k3s1`、Traefik `3.7.19`、Argo Rollouts `v1.11.0` 和 Gateway API 插件 `v0.18.0` 中验证。用缩短的观测窗口、返回版本的测试后端和可控的分析响应，实际观察到 `5% → 20% → 50% → 100%`，低样本信号停在 5%，失败信号生成 Failed AnalysisRun 并切回 stable。使用真实 CLI 跑通 JWT 内部预览、`promote`、`undo` 和 `--finish`，确认收尾更新 worker 并保存 Rollout 修订号。轻量演练单点抽样中，控制器和插件所在 Pod 约使用 `7m CPU / 47 MiB` 工作集。PromQL 使用真实 Prometheus `promtool` 独立验证。持续交易与业务对账将在 #49 演练。
