# 新旧版本回调与 worker 共存演练

演练日期为 2026-12-13，对应 [Issue #47](https://github.com/EthanChenLabs/reliable-trade/issues/47)。旧版从 `v0.2.1`（`4d04b62`）构建，新版从当前工作区（基于 `d8342e9`）构建。两个 server 和可独立启停的 worker 在隔离 Docker 网络中共享 MySQL 8.4、Redis 7.4 和 RabbitMQ 4.1。MySQL 迁移版本为 8，`dirty=false`；两个版本之间没有新增迁移。HTTP 测试直接指定 server 入口，以确定每次请求实际命中的版本。网关上的回调路由与发布流程见 [升级与回滚 Runbook](../runbooks/rollback.md#灰度期间的新旧版本共存)。

## 回调与重投

`TestCrossVersionCallbacks` 对两个方向分别创建一笔订单、支付与退款。另一版本接收签名回调并返回 `200 APPLIED`，原版本接收同一签名报文的重投并返回 `200 DUPLICATE`。两笔订单均最终退款成功，每笔各产生一次支付与退款状态推进，库存恢复，对账 `ERROR 0 / WARN 0`。

| 创建业务记录 | 首次处理支付与退款回调 | 接收重投 | 结果 |
| --- | --- | --- | --- |
| v0.2.1 | 当前版本 | v0.2.1 | 支付和退款各生效一次 |
| 当前版本 | v0.2.1 | 当前版本 | 支付和退款各生效一次 |

## worker 切换

每个阶段由两个 server 各创建两笔到期订单和两笔待退款订单。测试将关单截止时间置为当前时间，并等待真实 worker 扫描处理。每阶段的 4 笔关单和 4 笔退款均到达预期终态。每笔只有一次关单或退款成功状态推进，退款尝试数均为 1，库存守恒，对账 `ERROR 0 / WARN 0`。

| 阶段 | 关单 | 退款 | 对账 |
| --- | ---: | ---: | --- |
| 旧 worker 单独运行 | 4/4 | 4/4 | ERROR 0 / WARN 0 |
| 新旧 worker 并行 | 4/4 | 4/4 | ERROR 0 / WARN 0 |
| 旧 worker 正常停止，新 worker 单独运行 | 4/4 | 4/4 | ERROR 0 / WARN 0 |

业务阶段的 RabbitMQ 队列列表为空，任务由两个版本共用的 MySQL 表承载。另在同一个真实 RabbitMQ 上运行现有 AMQP 测试，断连重连、重新订阅和恢复发布均通过。V0.4 接入业务消息时将验证消息版本和消费幂等。

## 复跑

为隔离数据库设置 `RT_TEST_MYSQL_DSN`，将 `RT_TEST_STABLE_URL` 和 `RT_TEST_CANARY_URL` 指向使用同一测试库、默认测试 JWT 密钥和模拟渠道密钥的两个版本。测试检查两个 `/healthz` 返回的版本号不同。停止 worker 后验证回调；依次启动旧 worker、加入新 worker、正常停止旧 worker，并在每个阶段运行 worker 测试。

```bash
go test -v -count=1 ./tests/integration -run '^TestCrossVersionCallbacks$'
RT_TEST_COMPAT_WORKERS=1 go test -v -count=1 ./tests/integration -run '^TestCrossVersionWorkers$'
```

CI 设置 `RT_TEST_MYSQL_DSN` 时，回调测试也会用两个独立的进程内 server 实例检查跨副本重投。对接真实双版本时，通过上述 URL 环境变量使用独立运行的应用。
