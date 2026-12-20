# Runbook：MySQL 逻辑备份与 Binlog 时间点恢复（PITR）

适用于本地 Docker Compose（`deploy/compose`）与单节点 K3s（`deploy/k8s`）实验环境。隔离演练记录与实测 RTO/RPO 见 [2026-12-20 MySQL 备份与 PITR 演练报告](../reports/2026-12-20-mysql-backup-pitr.md)。

## 1. 适用边界与安全原则

- **普通应用发布故障不要恢复数据库备份**：发布异常应按 [升级与回滚手册](rollback.md) 回退镜像与配置，已提交的交易通过对账与补偿处理。
- **本手册仅用于数据库级灾难**：例如无 `WHERE` 误删/误更新、存储损坏或需要按历史时间点取证。
- **强制隔离恢复**：恢复操作**必须在独立的隔离 MySQL 实例上执行**，完成校验与 `cmd/reconcile` 对账后再决定切流或抽提受影响数据，严禁直接覆盖正在运行的主库。

## 2. MySQL 8.4 前置配置

[docker-compose.yml](../../deploy/compose/docker-compose.yml) 与 [mysql.yaml](../../deploy/k8s/middleware/mysql.yaml) 已统一开启以下参数：

| 参数 | 值 | 作用 |
| --- | --- | --- |
| `--server-id` | `1` | 启用二进制日志必需的实例标识 |
| `--log-bin` | `mysql-bin` | 固定 Binlog 文件前缀 |
| `--binlog-format` | `ROW` | 行级日志，确保时间点重放与源库状态严格一致 |
| `--binlog-row-image` | `FULL` | 记录修改前后完整行镜像，便于误操作取证与位点定位 |
| `--binlog-expire-logs-seconds` | `604800`（7 天） | 控制本地盘/PVC 占用，覆盖至少一周的增量恢复窗口 |
| `--sync-binlog` | `1` | 每次事务提交同步刷盘，最大限度降低崩溃时的 RPO |
| `--default-time-zone` | `+00:00` | 与应用日志统一 UTC，避免 `--stop-datetime` 时区偏移 |

核对运行中实例配置：

```bash
docker exec reliable-trade-mysql-1 sh -ec 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -e "SHOW VARIABLES WHERE Variable_name IN (\"log_bin\",\"binlog_format\",\"binlog_row_image\",\"sync_binlog\",\"binlog_expire_logs_seconds\",\"time_zone\")"'
```

## 3. 在线全量逻辑备份

使用 [scripts/mysql-backup.sh](../../scripts/mysql-backup.sh)，内部以 `mysqldump --single-transaction --quick --source-data=2 --flush-logs` 获取 InnoDB 一致性快照（不阻塞正常交易读写），自动解析快照对应的精确 Binlog 位点并生成 SHA-256 校验清单：

```bash
# Docker / Compose 环境
MODE=docker MYSQL_CONTAINER=reliable-trade-mysql-1 \
  bash scripts/mysql-backup.sh ./backups/mysql-manual

# 同时归档当前 Binlog 文件（用于离线备份或异机演练）
MODE=docker MYSQL_CONTAINER=reliable-trade-mysql-1 ARCHIVE_BINLOGS=1 \
  bash scripts/mysql-backup.sh ./backups/mysql-manual

# K3s 环境
MODE=k8s NAMESPACE=reliable-trade MYSQL_POD=mysql-0 ARCHIVE_BINLOGS=1 \
  bash scripts/mysql-backup.sh ./backups/mysql-k3s
```

备份目录结构：

- `full.sql.gz`：gzip 压缩的一致性全量 SQL 快照（含 `CHANGE REPLICATION SOURCE TO` 位点注释）。
- `manifest.env`：备份 UTC 时间、库名、`BINLOG_FILE`、`BINLOG_POS`、体积与耗时。
- `SHA256SUMS`：所有备份产物与归档 Binlog 的 SHA-256 校验值。
- `binlogs/`（当 `ARCHIVE_BINLOGS=1`）：归档的 `mysql-bin.*` 文件。

## 4. 确定恢复截断点

误操作发生后，先切出当前活跃 Binlog，再导出源库自全量备份以来的全部 Binlog 文件到独立目录：

```bash
# 1. 滚动切出当前活跃 Binlog，确保最新事务已落入稳定文件
docker exec reliable-trade-mysql-1 sh -ec 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -e "FLUSH BINARY LOGS"'

# 2. 导出所有 Binlog 到本地临时目录（K3s 使用 kubectl cp）
mkdir -p ./pitr-binlogs
for lf in $(docker exec reliable-trade-mysql-1 sh -ec 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -N -B -uroot -e "SHOW BINARY LOGS"' | awk '{print $1}'); do
  docker cp "reliable-trade-mysql-1:/var/lib/mysql/${lf}" "./pitr-binlogs/${lf}"
done
```

两种截断方式的选择：

1. **按 UTC 时间点（`--stop-datetime`）**：误操作与正常交易有明确秒级间隔时，直接取误操作前一秒的 UTC 时间（如 `2026-12-20 08:05:00`）。
2. **按精确字节位点（`--stop-file` + `--stop-position`）**：当同一秒内同时存在正常提交与误操作时，用 `mysqlbinlog` 定位误操作事务 `BEGIN` 前一条事件的 `end_log_pos`，实现同秒零误伤：
   ```bash
   docker exec reliable-trade-mysql-1 sh -ec \
     'TZ=UTC mysqlbinlog --no-defaults --database=reliable_trade --base64-output=DECODE-ROWS -v /var/lib/mysql/mysql-bin.000003 | grep -B 8 -E "### DELETE FROM \`reliable_trade\`\.\`orders\`" | head -n 25'
   ```

## 5. 隔离环境执行 PITR 恢复

### 5.1 拉起独立隔离目标库

```bash
docker run -d --name rt-pitr-target -p 13317:3306 \
  -e TZ=UTC -e MYSQL_ROOT_PASSWORD=root \
  -e MYSQL_DATABASE=reliable_trade -e MYSQL_USER=rt -e MYSQL_PASSWORD=rt \
  mysql:8.4 \
  --character-set-server=utf8mb4 --collation-server=utf8mb4_0900_ai_ci \
  --default-time-zone=+00:00 --transaction-isolation=READ-COMMITTED
```

### 5.2 运行恢复脚本

脚本会自动核验 `SHA256SUMS`、关闭恢复会话的 `sql_log_bin`、导入 `full.sql.gz`，再从 `manifest.env` 记录的 `(BINLOG_FILE, BINLOG_POS)` 起解码并重放 Binlog。

> [!NOTE]
> 官方 `mysql:8.4` 镜像基于 `mysql-community-server-minimal`，默认**不包含 `mysqlbinlog`**。`scripts/mysql-pitr-restore.sh` 会按顺序自动选择 `MYSQLBINLOG_IMAGE`（如 `MYSQLBINLOG_IMAGE=mysql:8.4-debian`）、宿主机 `mysqlbinlog` 或目标容器内的 `mysqlbinlog`，并将解码后的 SQL 先落盘校验退出码后再导入，避免静默漏重放。

```bash
# 方式 A：按 UTC 时间点恢复
bash scripts/mysql-pitr-restore.sh \
  --backup-dir ./backups/mysql-manual \
  --target-container rt-pitr-target \
  --binlog-dir ./pitr-binlogs \
  --stop-datetime "2026-12-20 08:05:00"

# 方式 B：按精确 Binlog 位点恢复（同秒级精准截断）
bash scripts/mysql-pitr-restore.sh \
  --backup-dir ./backups/mysql-manual \
  --target-container rt-pitr-target \
  --binlog-dir ./pitr-binlogs \
  --stop-file mysql-bin.000003 \
  --stop-position 48210
```

## 6. 恢复后验收清单

1. **核对订单与库存快照**：确认恢复点前已提交的订单总数、各状态分布与 SKU 库存符合预期，且误操作影响已被完全排除。
2. **运行只读对账**：
   ```bash
   RT_MYSQL_DSN='rt:rt@tcp(127.0.0.1:13317)/reliable_trade?parseTime=true&loc=UTC' \
     go run ./cmd/reconcile -since 24h -dry-run
   # 期望：ERROR 0，WARN 0
   ```
3. **决定切回方式**：
   - 若为局部误操作（如单租户/单表），仅从隔离库导出受影响数据并通过受控补偿修复，避免覆盖误操作后其他租户的新增交易；
   - 若为整库不可用，按故障止损流程切换应用 DSN 至已验收的新库并再次运行对账。

## 7. 已知限制

- 当前实验环境为单实例 MySQL，Binlog 与数据同在本地卷中。若整块磁盘或 PVC 物理损毁，RPO 取决于最近一次**异地归档**全量备份与增量 Binlog 的同步间隔；生产环境需配合定时异地上传 Binlog（如对象存储）或主从复制。
- `mysqldump` 适合中小数据量（万级日订单场景）；当数据量增长到数十 GiB 以上时，应评估物理热备工具（如 Percona XtraBackup）以缩短全量恢复阶段的 RTO。
