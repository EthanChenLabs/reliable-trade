# 演练报告：持续交易下的复合故障注入与双副本高可用切换（V0.5）

- 日期：2026-12-20
- 对应：[计划 §04 V0.5、§06 故障注入与高可用实验](../reliable-trade-plan.md)
- 代码：[tests/chaos/](../../tests/chaos/)（可复用 TCP 故障代理 `proxy.go` + 自动化复合故障测试 `compound_test.go`）
- 总览手册：[Runbook：故障分诊与恢复总览](../runbooks/incident-recovery.md)

## 1. 演练设计

在真实 Docker Compose 中间件（MySQL 8.4、Redis 7.4、RabbitMQ 4.1）前分别串接可动态切换模式的 TCP 故障代理（支持正常、强制断连 `Cut`、静默黑洞 `Blackhole`、延迟注入 `Delay`），在 4 并发持续发起真实交易（查库存 → 下单 → 创建支付 → 模拟支付回调，失败按同幂等键重试）的同时注入复合故障：

1. **场景一（`TestCompoundRedisAndMQOutageUnderLoad`）——三重复合故障与免重启自愈**：
   - Phase 1（1.2s）：全部依赖正常，验证基线 `/readyz 200 ok`。
   - Phase 2（1.8s）：**同时**将 Redis 切为静默黑洞（`Blackhole`）+ 将 RabbitMQ 强制切断（`Cut`），验证 Redis 熔断快速失败回源 MySQL、Outbox 积压不丢事件、核心交易持续推进。
   - Phase 3（0.8s + 1.0s）：在 Redis + RabbitMQ 仍中断的基础上，叠加切断 MySQL 800ms 后恢复，验证断库期间返回 `503 DB_UNAVAILABLE`（绝不返回 500）、客户端沿用同幂等键重试零重复扣减。
   - Phase 4：恢复 Redis 与 RabbitMQ（**不重启任何进程**），验证 `/readyz` 自动回到 `200 ok`、Outbox 全量补发并被 `order.notifier` 严格 1:1 消费、库存守恒且对账零差异。
2. **场景二（`TestMultiReplicaFailoverUnderLoad`）——双 Server 副本高可用摘流切换**：
   - 并行运行 `srvA` 与 `srvB` 两个独立实例，持续交易流量轮询分发；运行 1s 后令 `srvA` 进入摘流（`/readyz` 返 `503`）并关闭实例，由 `srvB` 单独承接后续 1.5s 流量，验证无缝切换与对账零差异。

## 2. 实测结果（`go test -race -count=1 -v ./tests/chaos/...`）

| 演练场景 | 耗时 | 关键观测指标 | 最终一致性与对账 |
| --- | ---: | --- | --- |
| `TestProxyModes` | 0.18s | 正常 / 40ms 延迟 / 断连 / 100ms 黑洞超时 / 恢复 5 种模式全部通过 | — |
| `TestCompoundRedisAndMQOutageUnderLoad` | 12.42s | 累计成交 **108 笔**（Phase 1 基线 `24` 笔；Phase 2 **Redis 黑洞 + MQ 断连期间仍成交 `45` 笔**）；库存读 `108` 次全部成功；MySQL 短暂切断期间准确返回 **`20` 次 `503 DB_UNAVAILABLE`、`0` 次 `500`**；MQ 中断期间 Outbox 峰值积压 **`53` 条**；恢复后 `/readyz` 自动回归 `200 ok`，`order_notifications` 补齐至 **108 / 108** | 订单数 `108 == 108`，库存 `available=392 / reserved=0`，`reconcile` **`ERROR 0 / WARN 0`** |
| `TestMultiReplicaFailoverUnderLoad` | 2.91s | 累计成交 **73 笔**（摘流前 `srvA` 承接 `40` 次请求、`srvB` 承接 `179` 次请求；`srvA` 摘流关闭后 `srvB` 100% 无缝接管） | 零失败、零重复扣款，`reconcile` **`ERROR 0 / WARN 0`** |

## 3. 高可用边界结论

- **无状态应用层（`server` / `worker`）**：多副本配合 `/readyz` 摘流与 `Connection: close`（以及幂等键与行锁/去重表），单实例崩溃或滚动重启时交易零中断、零重复。
- **辅助中间件层（Redis / RabbitMQ）**：Redis 故障自动熔断降级且不触发摘流；RabbitMQ 故障由 Outbox 表持久化缓冲并在重连后自动补发。两者**同时故障**时核心交易仍可在 MySQL 上持续推进。
- **核心存储层（MySQL）**：单实例 MySQL 仍为唯一强一致单点；短暂网络抖动由 `503 DB_UNAVAILABLE` + 客户端幂等重试兜底，逻辑/磁盘灾难由 [MySQL 备份与 Binlog PITR](../runbooks/mysql-backup-pitr.md) 隔离恢复；真正的数据库高可用需在生产环境引入主从/集群自动切换与异地 Binlog 归档。

## 4. 复跑命令

```bash
# 仅跑代理单元测试（无需外部中间件）
go test -race ./tests/chaos/... -run TestProxyModes

# 完整复合故障注入与双副本切换测试（接入 Compose 中间件，端口按 .env 调整）
RT_TEST_MYSQL_DSN='rt:rt@tcp(127.0.0.1:13306)/reliable_trade?parseTime=true&loc=UTC' \
RT_TEST_REDIS_ADDR='127.0.0.1:16379' \
RT_TEST_RABBITMQ_URL='amqp://rt:rt@127.0.0.1:15673/' \
go test -race -count=1 -v ./tests/chaos/...
```
