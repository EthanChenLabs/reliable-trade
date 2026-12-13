# 演练报告：升级与手动回滚（#11）

- 日期：2026-12-12
- 对应 issue：[#11](https://github.com/EthanChenLabs/reliable-trade/issues/11)；流程见 [Runbook：升级与回滚](../runbooks/rollback.md)
- 结论：在持续下单负载下完成 v0.2.0 → v0.2.1（含一个 Expand 迁移）升级、回滚到 v0.2.0、再次升级、坏配置发布失败后回滚、手动改坏镜像后回滚、跨版本 `--to` 回滚，**全程 0 失败请求、0 次重试**。每次发布后自动对账 ERROR 0 / WARN 0。回滚后 v0.2.0 在多了一列的新结构上正常读写。

## 环境

| 项目 | 说明 |
|---|---|
| 集群 | 单节点 K3s v1.35.0（Docker 容器内），首次用 `deploy/k8s/deploy.sh` 安装，此后只用 `scripts/upgrade.sh`、`scripts/rollback.sh` |
| 副本 | server ×2、worker ×1；MySQL 8.4、Redis 7.4、RabbitMQ 4.1 各 1 副本 |
| 负载 | 集群内单个 Pod，8 个并发循环，经 `server` Service 访问，约 400 次下单/秒。每轮下单 1 件，随后三选一：取消、发起支付并回调成功、不支付。连接错误或 502/503/504 用同一幂等键重试。负载工具为演练临时程序，未提交（正式工具见 #12） |

### 两个版本

两个镜像都在本机构建并导入 K3s（`reliable-trade:v0.2.0`、`reliable-trade:v0.2.1`），没有推送到 GHCR。

- **v0.2.0**：本 PR 的代码。
- **v0.2.1**：在 v0.2.0 上加了演练用的改动（未合入）：
  - 迁移 `000009_orders_source`：`ALTER TABLE orders ADD COLUMN source VARCHAR(16) NOT NULL DEFAULT ''`（Expand 型）
  - 下单时写入 `source = 'api'`
  - `deploy/k8s/config.yaml` 中 `RT_ORDER_EXPIRY_SCAN_INTERVAL` 从 `10s` 改为 `5s`，用来验证回滚会恢复配置
- **v0.2.2**（坏版本）：与 v0.2.1 同一镜像，但配置 `RT_APP_SHUTDOWN_TIMEOUT: "0s"` 无法通过校验，进程启动即退出。

## 结果

负载计数为负载工具的累计值。

| # | 场景 | 命令 | 耗时 | 结果 |
|---|---|---|---|---|
| 1 | 升级 v0.2.0 → v0.2.1 | `scripts/upgrade.sh reliable-trade:v0.2.1`（在 v0.2.1 代码目录） | 31 s | 先保存升级前状态为 baseline 记录。迁移 8 → 9 用时 10 ms；server、worker 依次滚动；对账 17,108 单 ERROR 0。0 失败 |
| 2 | 回滚到 v0.2.0 | `scripts/rollback.sh --yes` | 27 s | 自动选中 baseline 记录。提示迁移 9 保留不回退；`trade-config` 恢复为 `10s`；对账 34,313 单 ERROR 0。0 失败 |
| 3 | 再次升级到 v0.2.1 | 同 1 | 33 s | 识别出当前状态与上一条记录一致，不重复保存；迁移无变化（9 → 9）。0 失败 |
| 4 | 坏配置发布 v0.2.2 | `ROLLOUT_TIMEOUT=60s scripts/upgrade.sh reliable-trade:v0.2.2` | 60 s 后失败 | 迁移正常；新 server Pod CrashLoopBackOff，两个旧副本持续服务。脚本退出码 1，提示「部分发布（server=v0.2.2 worker=v0.2.1）」及回滚目标。0 失败 |
| 5 | 从部分发布回滚 | `scripts/rollback.sh --yes` | 32 s | 选中 v0.2.1 记录，恢复 `RT_APP_SHUTDOWN_TIMEOUT=20s`，server、worker 回到 v0.2.1，对账 96,693 单 ERROR 0。0 失败 |
| 6 | 手动改成不存在的镜像 | `kubectl set image deploy/server server=reliable-trade:does-not-exist` 后 `scripts/rollback.sh --yes` | 15 s | 新 Pod ErrImagePull，旧副本服务中。脚本识别出与最新记录不一致，回到最新记录；对账先用回滚前的镜像失败（拉不到），自动改用目标镜像，ERROR 0。0 失败 |
| 7 | 发布锁 | 手工创建 `trade-release-lock` 后运行两个脚本 | — | 均拒绝执行并显示持锁者；未改动集群 |
| 8 | dirty 迁移 | 手工把 `schema_migrations.dirty` 置 1 | — | `upgrade.sh` 前置检查拒绝；`rollback.sh` 在第 2 步停止并释放锁 |
| 9 | 跨版本回滚 | `scripts/rollback.sh --to <baseline 记录> --yes` | 31 s | 从 v0.2.1 回到 v0.2.0，迁移 9 保留。0 失败 |

场景 1–9 期间负载最后一次快照：127,954 次下单、255,904 次成功操作、0 失败、0 重试。

### 回滚后的旧版本与新结构

`orders.source` 按写入版本分布（停止负载后）：

```
source = ''     41,342   ← v0.2.0 写入（含回滚后），取列默认值
source = 'api'  89,489   ← v0.2.1 写入
```

v0.2.0 的代码不知道这一列，GORM 的 INSERT 不带它，MySQL 填默认值；查询不受多余列影响。这验证了 Runbook 的规则：新增 `NOT NULL` 列必须带默认值。若 000009 写成 `NOT NULL` 无默认值，回滚后的每次下单都会失败。现在 `TestMigrationsAreExpandOnly` 会在 CI 中拦下这种迁移。

### 停止负载后的对账与核对

```
检查：租户 1，订单 130831，SKU 3
结果：ERROR 0，WARN 0
```

订单 CANCELLED 43,610、PAID 43,612、PENDING_PAYMENT 43,609。库存累计扣减 43,612 = PAID 订单数；`reserved` 合计 43,609 = 待支付订单数。

## 发现与后续

1. **失败的发布会先替换共享 ConfigMap**（场景 4）。`deploy.sh` 在滚动前 apply `trade-config`，新 Pod 起不来时旧 Pod 虽然还在服务，但它们一旦重启（节点重启、被驱逐、liveness 失败）就会读到坏配置。本次用「部分发布时尽快回滚」写入 Runbook。彻底的做法是让配置随版本命名（如 `trade-config-<hash>`，Pod 模板引用对应名称），旧 ReplicaSet 永远引用旧配置。这也是 V0.3 引入灰度时要解决的问题，届时一并处理。**已由 [#41](https://github.com/EthanChenLabs/reliable-trade/issues/41) 解决**：配置改为不可变的 `trade-config-<hash>`，Runbook 中的权宜说明已删除。
2. **对账程序打进了应用镜像**。原镜像只有 server / worker / migrate，发布后无法在集群内对账。现在镜像包含 `/app/reconcile`，脚本以一次性 Job 运行（`deploy/k8s/reconcile.yaml`）。早于本 PR 的镜像没有这个文件；回滚到这类镜像时，脚本默认用回滚前的镜像对账，所以不受影响。
3. 演练没有覆盖从 GHCR 拉取正式标签（仓库还没有 `v0.2.x` 标签）。打出 v0.2.0、v0.2.1 两个标签后，应按 Runbook 在本机 K3s 上再走一遍场景 1、2。

## 本次改动

- `scripts/upgrade.sh`、`scripts/rollback.sh`、`scripts/lib/release.sh`：前置检查、发布锁、发布记录、对账 Job。
- `deploy/k8s/reconcile.yaml`；`Dockerfile` 增加 `cmd/reconcile`；`deploy.sh` 的 Deployment 等待时间可用 `ROLLOUT_TIMEOUT` 调整。
- `TestMigrationsAreExpandOnly`：迁移中出现删除、改名、改类型或无默认值的 `NOT NULL` 列时失败，首行声明 `-- contract:` 的文件除外。
- CI 对新脚本做 `bash -n` 检查。
