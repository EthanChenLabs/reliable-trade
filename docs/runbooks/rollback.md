# Runbook：升级与回滚（K3s 实验环境）

适用于按 [deploy/k8s](../../deploy/k8s/README.md) 部署的单节点环境。首次安装用 `deploy/k8s/deploy.sh`，之后的每次升级、回滚都用本页的两个脚本。演练记录见 [2026-12-12 升级与回滚演练](../reports/2026-12-12-upgrade-rollback.md)。

## 原则

按计划 §05 的顺序处理：**先止损，再回退镜像与配置，最后用对账核实数据**。

- 回滚只回退**镜像和配置**。数据库迁移**不回退**，也不整库恢复备份：已提交的订单、支付是真实发生的交易，靠对账发现问题、用补偿修正。
- 能做到这一点，前提是每个迁移都是 Expand 型（见「迁移兼容规则」），让上一个版本的代码可以在新结构上继续读写。
- 同一命名空间同一时间只进行一次发布。两个脚本共用一把发布锁（ConfigMap `trade-release-lock`）。`deploy.sh` 不检查这把锁，首次安装之后不要再直接运行它。

## 工具

已启用 Argo Rollouts 的命名空间使用[自动灰度发布流程](argo-rollouts.md)。

| 命令 | 作用 |
|---|---|
| `scripts/upgrade.sh [IMAGE]` | 前置检查 → 保存升级前状态 → `deploy.sh`（迁移 Job + 滚动更新）→ 保存发布记录 → 对账 |
| `scripts/rollback.sh` | 回到上一个已知良好版本（镜像 + 配置），然后对账 |
| `scripts/rollback.sh --list` | 列出发布记录 |
| `scripts/rollback.sh --to <记录>` | 回到指定记录，可跨多个版本 |
| `scripts/rollback.sh --image <镜像>` | 没有可用记录时，只换镜像、保留当前配置 |
| `scripts/canary.sh start/weight/tenant/abort/promote` | stable / canary 双版本按权重或租户分流（见 [deploy/k8s「网关与 canary」](../../deploy/k8s/README.md#网关与-canary)） |

**版本化配置**：`deploy/k8s/config.yaml` 是配置的唯一来源，但集群里不再有被反复改写的共享 `trade-config`。每份内容保存为一个不可变 ConfigMap `trade-config-<hash>`（标签 `trade-config=versioned`，hash 取排序后 `KEY=VALUE` 行的 SHA-256 前 10 位），server、worker 和迁移 Job 的 Pod 模板引用具体名称。所以：

- 改配置就是改 Pod 模板，会正常滚动更新；创建新配置本身不影响任何运行中的 Pod。
- 旧 ReplicaSet 始终引用旧配置。发布失败时，旧副本即使重启、被驱逐，加载的仍是旧配置。
- 回滚只把模板切回旧名称，不改写任何 ConfigMap；`kubectl rollout undo` 也会同时回到旧配置。
- 迁移 Job 用新配置启动，配置无法通过校验时（例如 `RT_APP_SHUTDOWN_TIMEOUT: "0s"`）在迁移这一步失败，应用不受影响。

配置值必须是单行文本（它们都以环境变量注入）。

**清理**：每次发布成功后回收不再需要的配置。被 Deployment、保留的旧 ReplicaSet（`revisionHistoryLimit: 3`）、未结束的 Job 或任一发布记录引用的配置保留，其余只保留最新的 5 份（`CONFIGS_KEEP`）。#41 之前的共享 `trade-config` 在没有 ReplicaSet 引用后自动删除。即使配置已被回收，回滚也会按记录里的内容重建同名配置。

**发布记录**是命名空间里带 `trade-release=record` 标签的 ConfigMap，保存当时的镜像、配置名及其全量内容和迁移版本，默认保留最近 20 条（`RELEASE_RECORDS_KEEP`）。Secret 不在记录里：轮换密钥要单独处理，不能靠回滚撤销。

公共环境变量：`KUBE_CONTEXT`、`NAMESPACE`（同 `deploy.sh`），`ROLLOUT_TIMEOUT`（每个 Deployment 等待滚动完成的时间，默认 `300s`），`CONFIGS_KEEP`，`SKIP_RECONCILE=1`，`RECONCILE_IMAGE`。

退出码：`0` 成功；`1` 前置检查或发布失败；`2` 发布或回滚已完成，但对账发现 ERROR 或没能运行，需要人工判断。

## 灰度期间的新旧版本共存

- **支付和退款回调**经过相同的网关入口。租户分流模式下，渠道回调没有业务 JWT，进入 stable；按请求权重分流时，首次投递和重投可能分别命中两个版本。两版共享模拟渠道签名密钥和 MySQL，保持回调 URL、签名原文、字段语义与渠道流水去重键兼容。已成功处理的回调在另一版本重投时仍返回 `200 DUPLICATE`。网关切换前后都按原渠道流水重投。
- **worker** 在 `canary.sh start`、`weight` 和 `tenant` 阶段继续运行 stable 镜像。晋升先滚动更新 `server`，再更新唯一的 worker Deployment。`maxSurge: 1` 允许新旧 worker 短时并行，关单通过事务行锁和状态复核去重，退款通过领取事务、尝试序号和确定性的渠道流水去重。晋升前中止只切回流量并缩容 canary；晋升部分完成时，按发布记录一起恢复 server 与 worker 的镜像和配置。
- **RabbitMQ** 在 V0.3 为应用连接、健康检查与 worker 心跳提供服务。关单和退款任务由 MySQL 扫描和领取，当前发布路径的兼容面是共享表、任务状态与回调协议。业务发布和消费、消息格式版本、持久化投递与消费幂等归入 V0.4 的 Outbox 与 MQ 演进。

发布前分别向新旧版本提交对方创建的支付和退款，并向另一版本重投同一签名报文。验证每笔只有一次状态推进，检查库存守恒及对账 `ERROR 0`。验证 worker 交接时，同时检查待关订单与待退款任务是否全部进入预期终态。见 [双版本共存演练](../reports/2026-12-13-version-coexistence.md)。

## 升级

### 前置检查

脚本会自动检查下列各项，任何一项不满足就退出，不改动集群：

1. 已用 `deploy.sh` 安装过（`server`、`worker` 两个 Deployment 存在）。
2. 没有其他发布持有锁。
3. 两个 Deployment 都没有暂停，且上一次滚动已完成、Pod 全部就绪。
4. 数据库迁移版本不是 dirty。
5. server 与 worker 运行同一个镜像。

执行前人工确认：

- [ ] `kubectl config current-context` 指向要操作的集群。
- [ ] 代码已切到目标版本：`git switch --detach v0.2.1`。清单与 `config.yaml` 取自当前目录。
- [ ] 目标镜像已发布（CI 的 publish 任务成功），私有包已配置 `ghcr` 拉取凭据。
- [ ] 本次新增的迁移都是 Expand 型（CI 中 `TestMigrationsAreExpandOnly` 通过）。
- [ ] 记下当前成功率作为基线（演练中用持续负载工具的计数；后续由 #12 的压测工具提供）。

### 执行

```bash
git switch --detach v0.2.1
scripts/upgrade.sh                    # 默认镜像：当前提交的 v* 标签，否则完整提交 SHA
scripts/upgrade.sh ghcr.io/ethanchenlabs/reliable-trade@sha256:…   # 或指定带摘要的镜像
```

### 验证点

1. 脚本输出 `升级完成`，退出码为 0。
2. 对账结果 `ERROR 0`。对账使用新镜像里的 `/app/reconcile`，以 Job 形式运行，结果写入 `reconciliation_runs`。
3. 版本与就绪：
   ```bash
   kubectl -n reliable-trade get deploy,pod -o wide
   kubectl -n reliable-trade port-forward service/server 18080:8080 &
   curl -fsS http://127.0.0.1:18080/healthz    # version 应为目标版本
   curl -fsS http://127.0.0.1:18080/readyz     # 三个依赖均为 ok
   ```
4. 观察 10 分钟：5xx 比例、P99、下单成功率与基线对比，阈值见下一节。

## 何时回滚

满足任一条件即回滚（计划 §05 的初始阈值）：

- 5xx 持续超过 1%，或 P99 超过基线 2 倍，或下单成功率下降超过 1 个百分点。
- 发布后对账出现 ERROR，且确认与新版本有关。
- 发现金额错误、重复扣款：**立即**回滚，不等观察期结束。
- `upgrade.sh` 报告「部分发布」（新 Pod 起不来、镜像拉不到）。旧副本仍在服务，且仍引用旧配置，重启后也不受影响；可以先查明原因（新 Pod 日志、事件）再回滚，但不要让部分发布状态长期存在。

## 回滚

```bash
scripts/rollback.sh            # 显示回滚计划，确认后执行
scripts/rollback.sh --yes      # 不询问
```

默认目标是从新到旧第一条与当前运行状态（镜像 + 配置）**不同**的记录：升级中途失败、有人手动 `kubectl set image` 过时，就是最新记录；正常情况下就是上一个版本。所以连续执行两次会在两个版本之间来回切换，和 `kubectl rollout undo` 相同；要回退更早的版本，用 `--list` 找到记录，再用 `--to`。

脚本按以下顺序执行：

1. **停止扩量**：取得发布锁，阻止新的升级；按权重或租户灰度时先把流量全部切回 stable（canary 副本保留，确认后 `scripts/canary.sh abort`）；如果 Deployment 被暂停则恢复（暂停状态下无法回滚）；有 HPA 时给出提示。
2. **检查数据库**：迁移版本为 dirty 时停止，按「迁移失败」处理。比目标版本多出的迁移保留不动，并列出版本号。
3. **准备配置**：找到记录对应的 `trade-config-<hash>`；如果已被回收，按记录内容重建（内容相同则名称相同）。不改写任何现有 ConfigMap。
4. **回退镜像与配置**：server、worker 的 Pod 模板依次切到目标镜像和配置名，等待就绪。仍是 `maxUnavailable: 0`，旧版本副本在新 Pod 就绪前一直服务。
5. **对账**：默认用回滚前的镜像运行对账，因为数据库仍是新结构，新版本的对账程序与之匹配；该镜像不可用（比如本次发布镜像根本拉不到）时自动改用目标镜像。

### 回滚后的验证点

1. 脚本输出 `回滚完成`，退出码为 0，对账 `ERROR 0`。
2. `/healthz` 的 `version` 为目标版本，`/readyz` 正常。
3. 成功率、5xx 回到基线。
4. 记录事件：时间、从哪个版本回到哪个版本、触发原因、对账 run_id。

## 数据修复

回滚不处理已经写入的数据。对账有 ERROR 时：

1. 用 `reconciliation_issues` 中的 run_id 找出问题单，按 [对账说明](../architecture/reconciliation.md) 的处理建议分类。
2. 金额、库存、支付状态的修正一律走补偿（退款、释放预占、补记状态日志），留下审计记录。**不要**直接 UPDATE 业务表，也不要用备份覆盖整库。
3. 修正后重新运行对账，直到 ERROR 为 0。

## 场景速查

| 现象 | 应用状态 | 处理 |
|---|---|---|
| 迁移 Job 失败或超时 | 未改动，仍是旧版本 | 见「迁移失败」。不需要回滚应用 |
| 迁移 Job 报配置校验错误 | 未改动，仍是旧版本 + 旧配置 | 修正 `config.yaml` 后重新升级 |
| 新 Pod CrashLoopBackOff / ErrImagePull，`upgrade.sh` 报告部分发布 | 旧副本服务中，仍引用旧配置 | 查明原因后 `scripts/rollback.sh` |
| 灰度中 canary 指标异常 | stable 未变，canary 承担部分流量 | `scripts/canary.sh abort`（流量切回 stable 后缩容 canary） |
| 升级成功，观察期发现问题 | 新版本 | `scripts/rollback.sh` |
| 有人手动改了镜像或配置 | 与最新记录不一致 | `scripts/rollback.sh` 回到最新记录 |
| 脚本报告「另一个发布正在进行」 | — | 确认持锁的进程已经结束（锁里写了主机与 pid），再 `scripts/rollback.sh --force` |
| 没有任何发布记录 | — | `scripts/rollback.sh --image <上一个稳定镜像>`，或下面的手工步骤 |

### 迁移失败

`deploy.sh` 在迁移失败时直接退出，不会改动应用。

1. 查看日志：`kubectl -n reliable-trade logs job/<trade-migrate-…>`（Job 保留一天）。
2. 查看状态：`kubectl -n reliable-trade exec mysql-0 -c mysql -- sh -c 'MYSQL_PWD=$MYSQL_PASSWORD mysql -h127.0.0.1 -urt reliable_trade -e "SELECT * FROM schema_migrations"'`。
3. 如果是 dirty：MySQL 的 DDL 不能在事务里回滚，一个多语句迁移可能只执行了一半。对照迁移文件，手工补完剩余语句或撤销已执行的部分，然后用 `migrate force <版本>` 标记为干净状态（用目标镜像的 `/app/migrate`，参照 `deploy/k8s/migrate.yaml` 起一个一次性 Job，命令改为 `["/app/migrate", "force", "<版本>"]`）。
4. 修复迁移文件、重新发布镜像后，再次运行 `scripts/upgrade.sh`。

`migrate down` 只用于本地开发，不在这个流程里使用。

### 脚本不可用时的手工回滚

```bash
ns=reliable-trade
kubectl -n $ns get cm -l trade-release=record                     # 找到目标记录
image=$(kubectl -n $ns get cm <记录> -o go-template='{{.data.image}}')
config=$(kubectl -n $ns get cm <记录> -o go-template='{{.data.config}}')
kubectl -n $ns get cm "$config"                                   # 确认配置还在；不在时用脚本回滚（会按记录重建）
for c in server worker; do
  kubectl -n $ns patch deployment $c -p "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"$c\",\"image\":\"$image\",\"envFrom\":[{\"configMapRef\":{\"name\":\"$config\"}}]}]}}}}"
  kubectl -n $ns rollout status deployment/$c
done
```

只想撤销上一次 Pod 模板变化时，也可以用 `kubectl rollout undo deployment/server deployment/worker`。旧 ReplicaSet 引用的是旧配置名，所以配置会一起回退。

## 迁移兼容规则

回滚依赖「上一个版本的代码能在新结构上运行」。因此：

1. **只做 Expand**：加表、加列、加索引。新增 `NOT NULL` 列必须带 `DEFAULT`，否则旧代码的 INSERT 会失败。
2. **不在同一个版本里删除或改名**：删列、删表、改名、改类型（Contract）要等使用它的代码已经下线一个版本后再单独发布，并在迁移文件首行写 `-- contract: <原因>`。Contract 发布之后，回滚目标不能早于它之前的版本，发布说明里要写清楚。
3. **改语义分步走**：例如把字段拆成两列，按「加新列 → 双写 → 回填 → 读切换 → 停写旧列 → 删除旧列（Contract）」分多个版本完成（计划 §05）。
4. **迁移本身不依赖新代码**：迁移在新版本 Pod 启动前执行，此时旧代码仍在处理请求。大表 DDL 先评估锁表时间。

`internal/platform/migrator` 的 `TestMigrationsAreExpandOnly` 在 CI 中检查第 1、2 条：出现 `DROP`、`RENAME`、`MODIFY`、`CHANGE`、`TRUNCATE`，或新增无默认值的 `NOT NULL` 列时失败，除非文件首行声明 `-- contract:`。完整步骤与回滚边界演练见 [MySQL Expand/Contract 迁移演练](../reports/2026-12-14-expand-contract.md)。
