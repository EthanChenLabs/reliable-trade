# 演练报告：MySQL 逻辑备份与 Binlog 时间点恢复（PITR）

- 日期：2026-12-20
- 对应：[计划 §04 V0.5、§06 备份与恢复](../reliable-trade-plan.md)
- 环境：本地 Docker 隔离双容器（源库 `rt-pitr-src`、目标库 `rt-pitr-dst`，均为 `mysql:8.4`，显式开启 `ROW` Binlog 与 `UTC` 时区）+ 真实编译运行的 `cmd/migrate`、`cmd/devtool`、`cmd/server`、`cmd/reconcile`
- 手册：[Runbook：MySQL 逻辑备份与 Binlog 时间点恢复](../runbooks/mysql-backup-pitr.md)

## 演练目标与设计

验证在持续交易写入后的数据库级灾难场景（误删 `orders` 全表并将 `inventories.available` 清零）下：

1. 使用 [scripts/mysql-backup.sh](../../scripts/mysql-backup.sh) 对运行中 MySQL 8.4 执行在线一致性逻辑备份（`--single-transaction --source-data=2 --flush-logs`），产出压缩快照、精确 Binlog 位点清单与 `SHA256SUMS`。
2. 在备份之后继续产生增量交易（仅存于 Binlog，不在全量快照中），随后在源库注入灾难性误操作。
3. 使用 [scripts/mysql-pitr-restore.sh](../../scripts/mysql-pitr-restore.sh) 在**独立隔离目标库**上分别验证「按 UTC 时间点（`--stop-datetime`）」与「按精确字节位点（`--stop-file` + `--stop-position`）」两种恢复模式。
4. 记录实测 RTO / RPO，并在恢复库上执行 `cmd/reconcile -dry-run` 核验交易与库存一致性。

## 演练时间线与实测数据

| 阶段 | 动作 | 源库 / 产物状态 |
| --- | --- | --- |
| 1. 备份前基线交易（Batch A） | 通过真实 `cmd/server` 执行 10 笔下单+模拟支付回调、2 笔下单+取消 | 订单 12 笔（`PAID 10`、`CANCELLED 2`），`SKU-001` 库存 `available=90, reserved=0` |
| 2. 在线全量备份 | `MODE=docker MYSQL_CONTAINER=rt-pitr-src bash scripts/mysql-backup.sh` | 耗时 **1s**，gzip 快照 `6,369 B`，精确位点 `mysql-bin.000004:158`，`SHA256SUMS` 生成 |
| 3. 备份后增量交易（Batch B） | 继续执行 8 笔下单+模拟支付回调、1 笔下单+取消（**仅存在于 Binlog**） | 累计订单 **21 笔**（`PAID 18`、`CANCELLED 3`），`SKU-001` 库存 `available=82, reserved=0` |
| 4. 记录安全点 | 读取源库 UTC 时间与 `SHOW BINARY LOG STATUS` | 安全时间点 `2026-12-20 08:20:45`（UTC），安全位点 `mysql-bin.000004:40585` |
| 5. 模拟灾难 | 间隔 2 秒后在源库执行 `DELETE FROM orders; UPDATE inventories SET available = 0;` | 源库 `orders=0`、`SKU-001 available=0` |
| 6. 切出并导出 Binlog | `FLUSH BINARY LOGS` 并导出 `mysql-bin.*` 到本地目录 | 捕获包含 Batch B 与灾难事件的完整 Binlog |

## 恢复结果与实测 RTO / RPO

在全新隔离容器 `rt-pitr-dst` 上分别执行两次完整恢复（先核验 `SHA256SUMS`，再恢复全量快照，最后重放 Binlog）：

| 恢复模式 | 截断参数 | 全量导入 | Binlog 重放 | 实测总 RTO | 恢复订单数 | `SKU-001` 库存 | 实测 RPO（安全点前） | `cmd/reconcile` |
| --- | --- | ---: | ---: | ---: | --- | --- | --- | --- |
| 按 UTC 时间点 | `--stop-datetime "2026-12-20 08:20:45"` | 2s | 1s | **3s** | 21 笔（`PAID 18`、`CANCELLED 3`） | `available=82, reserved=0` | **0 笔事务丢失** | `ERROR 0，WARN 0`（11ms） |
| 按精确字节位点 | `--stop-file mysql-bin.000004 --stop-position 40585` | 2s | <1s | **2s** | 21 笔（`PAID 18`、`CANCELLED 3`） | `available=82, reserved=0` | **0 笔事务丢失** | `ERROR 0，WARN 0`（12ms） |

两次恢复结果均完整找回备份前的 12 笔基线订单与备份后仅存于 Binlog 中的 9 笔增量订单，且 100% 排除了安全点之后的 `DELETE FROM orders` 与库存清零误操作。

## 演练中发现并修复的问题

首轮实操演练暴露出两个真实工程问题，已当场修复并复跑验收：

1. **官方 `mysql:8.4` 镜像默认不含 `mysqlbinlog`**：`mysql:8.4` 基于 `mysql-community-server-minimal`，只内置 `mysqld`、`mysql`、`mysqldump` 与 `mysqlsh`，在容器内直接执行 `mysqlbinlog` 会报 `command not found`。
2. **POSIX `sh` 管道默认无 `pipefail` 会静默吞掉上游失败**：初版脚本在容器内用 `sh -ec '{ mysqlbinlog ...; } | mysql'` 执行重放，结果 `mysqlbinlog` 缺失时整条命令仍返回退出码 0，只恢复了全量快照（12 笔），静默遗漏了 9 笔增量订单。

修复方式（见 [scripts/mysql-pitr-restore.sh](../../scripts/mysql-pitr-restore.sh)）：

- 将 Binlog 解码与导入拆分为两步：先解码落盘至临时 SQL 文件并严格校验退出码，确认成功后再导入目标库，杜绝静默漏重放。
- 按优先级自动查找 `mysqlbinlog`：`MYSQLBINLOG_IMAGE` 独立容器 → 宿主机 `mysqlbinlog` → 目标容器内 `mysqlbinlog`；三者均不可用时立即报错退出并给出修复提示。

## 复跑说明

1. 启动两个带显式 Binlog 参数的 `mysql:8.4` 容器（源库与隔离目标库），在源库执行迁移、初始化数据与两批交易。
2. 用 `scripts/mysql-backup.sh` 备份源库，记录安全 UTC 时间点与 `SHOW BINARY LOG STATUS` 位点，注入误操作并 `FLUSH BINARY LOGS`。
3. 用 `scripts/mysql-pitr-restore.sh` 分别以 `--stop-datetime` 和 `--stop-file`/`--stop-position` 恢复至隔离目标库，并对目标库运行 `cmd/reconcile -dry-run`。
