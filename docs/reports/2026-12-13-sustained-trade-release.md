# 持续交易下的滚动升级与回滚演练

演练日期为 2026-12-13，覆盖从已发布的提交镜像 `62e5248` 滚动升级到 `v0.2.0`，再按发布记录回滚到原版本。对应 [Issue #13](https://github.com/EthanChenLabs/reliable-trade/issues/13)。

## 环境与负载

| 项目 | 实测配置 |
|---|---|
| 节点 | Windows Docker Desktop 内的独立单节点 K3s `v1.35.11+k3s1`，Linux amd64 |
| 节点容量 | 28 个逻辑 CPU，约 15.5 GiB 内存 |
| 容器运行时 | containerd `2.2.10-k3s1` |
| 命名空间与存储 | `reliable-trade-k3s-report`，K3s `local-path` StorageClass |
| 负载工具源码 | 已合并的 `main` 提交 `993221a`，编译为 Linux amd64 二进制 |

- 客户端从 K3s 节点直连 server 的 ClusterIP，整个演练使用同一个 Service 地址。server 两副本，worker 一副本，滚动策略为 `maxUnavailable=0`、`maxSurge=1`。MySQL 8.4、Redis 7.4、RabbitMQ 4.1 单副本，各使用独立持久卷。
- 单个模拟租户，单 SKU 初始可售 2,000 件。使用已合入的客户端，每秒发起 3 笔交易，持续 190 秒，并发上限 8。每笔购买 1 件，每 5 笔中有 1 笔在支付前取消，其余发起支付并提交签名模拟回调。重试共享同一个订单幂等键与渠道流水号。负载配置与上一轮 kind 验收相同。见[负载客户端](../../tests/load/README.md)和[kind 验收记录](../../tests/load/drill-results.md)。
- 应用镜像从 GHCR 获取后导入 K3s 的 containerd，使用本地标签。基线摘要为 `sha256:051a29ecceec839258f8b705472ca1a3a08e828f5f1a85cfdd249d1d2d5f631b`，`v0.2.0` 摘要为 `sha256:b64e26b575789f5803dcaa81600b89117a6985f7facae4474923b395b8f447f0`。见[基线发布流水线](https://github.com/EthanChenLabs/reliable-trade/actions/runs/48949536276)和[版本镜像流水线](https://github.com/EthanChenLabs/reliable-trade/actions/runs/48966270678)。

## 执行步骤

1. 用 `deploy/k8s/deploy.sh` 在独立命名空间安装基线。等待数据库迁移、server 和 worker 就绪，再启动持续下单。记录 `/healthz` 的基线版本和启动时刻。
2. 把阶段标为 `upgrade`，执行 `bash scripts/upgrade.sh reliable-trade:v0.2.0`。脚本保存升级前的发布记录，跑迁移 Job，滚动更新 server 和 worker，最后执行对账。脚本返回后确认 `/healthz` 报告 `v0.2.0`，继续采样约 15 秒。
3. 把阶段标为 `rollback`，执行 `bash scripts/rollback.sh --yes`。脚本按前一条发布记录恢复镜像和应用配置，数据库仍使用迁移版本 8。确认 `/healthz` 回到基线，再持续采样至负载结束。
4. 用 `load summary` 按交易发起时的阶段汇总。用 `load verify` 逐笔核对 MySQL 订单、支付和状态日志，并用 `v0.2.0` 的 `/app/reconcile` 对实验租户单独对账。见[升级与回滚 Runbook](../runbooks/rollback.md)。

## 分阶段结果

| 阶段 | 订单数 | 交易成功率 | 交易 P99（ms） | 首次 HTTP 成功数 | HTTP P99（ms） |
|---|---:|---:|---:|---:|---:|
| 基线 | 38 | 100% | 36.59 | 107/107 | 15.12 |
| 升级中 | 115 | 100% | 48.59 | 322/322 | 23.12 |
| 升级后 | 46 | 100% | 59.49 | 129/129 | 19.69 |
| 回滚中 | 95 | 100% | 54.69 | 266/266 | 20.94 |
| 回滚后 | 276 | 100% | 46.81 | 772/772 | 22.19 |
| 全程 | 570 | 100% | 49.55 | 1,596/1,596 | 22.14 |

交易 P99 从下单开始计到支付回调或取消获得确认，HTTP P99 按单次请求计算。每个阶段的首次 HTTP 成功率均为 100%，客户端没有记录重试。按阶段标记计算，升级约 38.6 秒，回滚约 31.8 秒，均包括脚本的发布后对账。

## 逐笔核对与对账

| 项目 | 结果 |
|---|---|
| 客户端与数据库 | 570 / 570 匹配，0 条缺失、额外或不一致记录 |
| 支付 | 456 笔 `PAID`，每笔有一笔匹配支付和一条已应用回调 |
| 取消 | 114 笔 `CANCELLED`，无支付记录 |
| 库存 | 可售 1,544，预占 0 |
| 升级后 | `run_id=1`，142 笔订单，`ERROR 0`、`WARN 0` |
| 回滚后 | `run_id=2`，285 笔订单，`ERROR 0`、`WARN 0` |
| 停止负载后 | `run_id=3`，570 笔订单，`ERROR 0`、`WARN 0` |

回滚目标发布记录为 `trade-release-20261213-065241`。演练编号为 `rt13-20261213065220`。升级后和回滚后的对账是运行时快照，最后一次覆盖完整负载。

## 发现与限制

- 本轮未发现需要新增修复的丢单、重复支付或发布失败。回滚目标的旧镜像没有 `/app/reconcile`，本次确认回滚脚本使用回滚前的 `v0.2.0` 镜像完成对账。相关实现见[升级与回滚 PR #30](https://github.com/EthanChenLabs/reliable-trade/pull/30)。
- 本轮覆盖正常滚动升级和手动回滚，两个镜像的数据库迁移版本都为 8。此前演练覆盖了新增字段后的兼容回滚、坏配置和探针故障。见[扩展迁移与回滚报告](2026-12-12-upgrade-rollback.md)、[优雅退出与探针报告](2026-12-12-graceful-shutdown-probes.md)和[数据库断连修复 PR #28](https://github.com/EthanChenLabs/reliable-trade/pull/28)。
- 单节点和单副本中间件存在单点故障。3 笔/秒、190 秒、单租户和短基线用于验证发布流程与交易一致性，无法据此评估生产可用性或容量。镜像预先导入，实测耗时也不包含集群在线拉取镜像的时间。
