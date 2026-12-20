# Runbook：故障分诊与恢复总览

本页汇总 `reliable-trade` 全部运行期故障的快速分诊决策树与专项手册入口，用于值班排查时在 1 分钟内定位影响面、止损动作与恢复验收标准。

## 1. 一分钟分诊决策树

```mermaid
flowchart TD
    alert["告警 / 用户报错 / 发布异常"] --> readyz["检查 /readyz 与 Prometheus 告警"]
    readyz -->|"200 degraded (redis=degraded)<br/>RTRedisDegraded"| redis["Redis 降级：交易正常，勿重启或回滚<br/>转 redis-recovery.md"]
    readyz -->|"503 unavailable (rabbitmq=fail)<br/>rt_outbox_pending 上升"| mq["RabbitMQ 中断：交易正常，事件留在 Outbox<br/>修复 Broker 后自动补发，转 outbox-mq.md"]
    readyz -->|"200 ok 但 RTMQDeadLetters 触发"| dlq["死信隔离：devtool mq-replay -dry-run 排查<br/>修复/升级后安全重放，转 outbox-mq.md"]
    readyz -->|"503 unavailable (mysql=fail)<br/>大量 503 DB_UNAVAILABLE / BUSY"| db{"MySQL 故障类型？"}
    db -->|"连接中断 / 锁冲突 / 临时宕机"| db_net["恢复 MySQL 连接或释放行锁<br/>客户端沿用幂等键重试，恢复后对账"]
    db -->|"误删表 / 逻辑损坏 / 磁盘损毁"| pitr["隔离环境全量 + Binlog PITR 恢复<br/>对账后再抽提或切流，转 mysql-backup-pitr.md"]
    readyz -->|"仅新版本 5xx / P99 / 下单率异常<br/>RTVersion*"| rel["发布缺陷：停止灰度或回滚镜像与配置<br/>转 rollback.md / argo-rollouts.md"]
```

## 2. 故障现象速查与专项手册

| 现象 / 告警 | 核心交易是否中断 | 立即止损动作 | 专项手册 | 对应演练报告 |
| --- | --- | --- | --- | --- |
| `/readyz` 返回 `200 degraded`、`RTRedisDegraded` | **否**（缓存直连 MySQL，限流回退本地） | **不要重启或回滚应用**；关注 MySQL 读压并恢复/清空 Redis | [Redis 降级与故障恢复](redis-recovery.md) | [2026-12-20 Redis 降级演练](../reports/2026-12-20-redis-degradation.md) |
| `/readyz` 返回 `503`（`rabbitmq=fail`）、`rt_outbox_pending` 上升 | **否**（下单/支付/退款落库与 Outbox 正常） | 修复或重启 RabbitMQ；`worker` 自动重连补发 | [Outbox 与 MQ 死信重放](outbox-mq.md) | [2026-12-20 Outbox/MQ 演练](../reports/2026-12-20-outbox-mq.md) |
| `RTMQDeadLetters` 告警 | **否**（问题消息已隔离，不阻塞主队列） | `devtool mq-replay -consumer <名> -dry-run` 查看原因，升级或修复后按 `-reason` 重放 | [Outbox 与 MQ 死信重放](outbox-mq.md) | [2026-12-20 Outbox/MQ 演练](../reports/2026-12-20-outbox-mq.md) |
| 503 `BUSY`（`rt_db_lock_conflicts_total` 飙升） | 局部热点受阻 | 排查热点 SKU 行锁或断网遗留事务（`information_schema.innodb_trx`，默认 `session_wait_timeout=20s` 自动清理） | [Prometheus 与指标](prometheus.md) | [2026-12-12 断网行锁](../reports/2026-12-12-db-partition-row-locks.md) · [2026-12-20 容量评估](../reports/2026-12-20-load-capacity-report.md) |
| 503 `DB_UNAVAILABLE`（`mysql=fail`） | **是**（写事务失败并返回可重试 503） | 恢复 MySQL 实例或网络；客户端沿用原 `Idempotency-Key` 重试，绝不返回假成功 | [复合故障注入演练](../reports/2026-12-20-chaos-fault-injection.md) | [2026-12-20 复合故障注入](../reports/2026-12-20-chaos-fault-injection.md) |
| 误删/误改业务表或数据盘损坏 | **是** | **禁止直接覆盖主库**；拉起隔离目标库按全量 + Binlog PITR 恢复并验证对账 | [MySQL 备份与 Binlog PITR](mysql-backup-pitr.md) | [2026-12-20 PITR 演练](../reports/2026-12-20-mysql-backup-pitr.md) |
| 灰度或升级后 `RTVersionHigh5xxRatio` / `P99` / `OrderSuccessDrop` | 仅新版本受影响 | 灰度阶段 `scripts/canary.sh abort`（或 Argo 自动中止）；全量阶段 `scripts/rollback.sh`（不回退数据库迁移） | [升级与回滚](rollback.md) · [Argo Rollouts](argo-rollouts.md) | [2026-12-13 自动灰度中止](../reports/2026-12-13-argo-canary-abort.md) |
| 单个 `server` Pod 被杀或节点故障 | **否**（多副本下由就绪探针与 `Connection: close` 摘流切换） | 确认健康副本承接流量并观察自动重建 | [升级与回滚](rollback.md) | [2026-12-12 优雅退出](../reports/2026-12-12-graceful-shutdown-probes.md) · [2026-12-20 复合故障注入](../reports/2026-12-20-chaos-fault-injection.md) |

## 3. 通用恢复后验收铁律

无论哪类故障处置完毕，**必须按以下 4 项闭环验收**后才可解除响应：

1. **健康探针**：所有 `server` 与 `worker` 实例 `/readyz` 返回 HTTP `200` 且 `status == "ok"`（`mysql`、`redis`、`rabbitmq` 三项均为 `ok`）。
2. **积压清零**：`rt_outbox_pending == 0`、`rt_order_expiry_backlog` 回落至 0、目标消费者死信队列无未处理业务消息。
3. **指标回归**：`rt_redis_available == 1`、`rt_rabbitmq_connected == 1`，5xx 比例与 P99 回到基线，Prometheus 告警全部解除。
4. **对账零差异**：执行只读对账，确认 `ERROR 0`、`WARN 0`（若发现异常单，按 [对账规则](../architecture/reconciliation.md) 走受控补偿，**不手工直接 `UPDATE` 业务表**）：
   ```bash
   go run ./cmd/reconcile -since 24h -dry-run
   ```
