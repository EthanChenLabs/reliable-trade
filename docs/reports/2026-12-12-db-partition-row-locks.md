# 演练报告：应用与 MySQL 断网后遗留事务持有库存行锁

- 日期：2026-12-12
- 来源：#10 优雅退出演练（`2026-12-12-graceful-shutdown-probes.md`「发现 2」）
- 环境：云端容器内 Docker，MySQL 8.4.13，两个 server（srvA / srvB）+ 一个 worker，Redis 7、RabbitMQ 3

## 现象与原因

一个 server 与 MySQL 之间网络静默中断（丢包，不发 FIN/RST）时，它正在执行的事务已在 MySQL 侧加了 `inventories` 行锁。MySQL 会话此时处于「等待客户端下一条命令」状态，收不到断开信号，事务一直不提交也不回滚：

- 持锁上限由会话 `wait_timeout` 决定，默认 28800 秒（8 小时）；网络恢复后 MySQL 重传收到 RST 才会回滚。
- 其他实例同一 SKU 的下单在行锁上排队，默认 `innodb_lock_wait_timeout` 为 50 秒，远长于客户端超时，表现为健康实例下单全部超时。

应用侧的 context 取消、连接池关闭都只作用于本端 socket，到不了 MySQL，因此必须由服务端自己清理。

## 修复

`database.Open` 在 DSN 中加入会话级系统变量（驱动在每个新连接上执行 `SET`），DSN 已显式指定同名参数时以 DSN 为准：

| 配置 | 环境变量 | 默认 | 作用 |
|---|---|---|---|
| `mysql.session_wait_timeout` | `RT_MYSQL_SESSION_WAIT_TIMEOUT` | 20s | 会话 `wait_timeout`。断网后遗留事务最多再持锁约这么久，之后服务端断开并回滚 |
| `mysql.lock_wait_timeout` | `RT_MYSQL_LOCK_WAIT_TIMEOUT` | 5s | 会话 `innodb_lock_wait_timeout`。等锁请求尽早失败，返回 503 `BUSY` + `Retry-After: 1` |
| `mysql.conn_max_idle_time` | `RT_MYSQL_CONN_MAX_IDLE_TIME` | 8s（原 5m） | 须不超过 `session_wait_timeout` 的一半，避免连接池复用已被服务端断开的空闲连接 |

取舍：

- `wait_timeout` 只计算会话两条命令之间的空闲时间，不限制单条 SQL 的执行时长。本项目事务内没有外部调用，语句间隔为毫秒级，20 秒留有充足余量。调得更小能更快释放锁，代价是事务内任何意外停顿都会被服务端断开。
- 选会话级而不是改 MySQL 全局参数：不依赖数据库运维权限，托管数据库同样适用；`cmd/migrate` 使用独立连接，不受影响。
- 也评估过服务端 TCP keepalive：需要调整 MySQL 所在节点或 Pod 的内核参数，效果与 `wait_timeout` 相近，暂不采用。
- 锁等待超时（1205）与死锁（1213）由 `httpserver.WriteError` 统一映射为 503。下单的幂等键与订单在同一事务中写入，失败时一并回滚，客户端用同一 Idempotency-Key 重试是安全的。

## 验证

### 单连接

探针程序开启事务、`UPDATE` 一行后挂起，用 `nsenter ... iptables -j DROP` 双向丢弃其 3306 流量，每秒查询 `information_schema.innodb_trx`：

| | 会话变量 | 结果 |
|---|---|---|
| 修复前 | `wait_timeout=28800`，`innodb_lock_wait_timeout=50` | 断网 43 秒后事务仍在，其他会话更新该行报 1205；探针容器删除后会话仍残留，需手动 `KILL` |
| 修复后 | `wait_timeout=20`，`innodb_lock_wait_timeout=5` | 断网 17 秒后事务回滚（断网前已空闲约 3 秒），其他会话立即更新成功 |

### 带负载

两个 server 各 8 并发持续下单同一热点 SKU，第 20 秒切断 srvA 与 MySQL 的网络 43 秒后恢复。修复前一轮通过环境变量把三个参数设回原值（`0s` / `0s` / `5m`），其余代码相同。

| | srvB（健康实例）在断网期间 | 全程 srvB 成功 / 失败 |
|---|---|---|
| 修复前 | 约 55 秒 0 成功（断网全程，加上恢复后 MySQL 收到 RST 前的十余秒），请求在 10 秒客户端超时上失败 | 8,656 / 40 超时 |
| 修复后 | 前约 20 秒等锁，请求 5 秒后得到 503 `BUSY`；遗留事务回滚后立即恢复，单实例吞吐翻倍（承接全部负载） | 24,945 / 26 个 503 |

修复后 `innodb_trx` 中运行超过 2 秒的事务在断网约 22 秒后清零。srvA 断网期间请求超时，属预期（K8s 下由 readiness 摘流，见 #10 报告）。

### 对账

两轮负载后（订单 53,590）运行 `cmd/reconcile`：ERROR 0，WARN 0。worker 关完全部超时订单（53,590 单全部 CLOSED，`reserved` 归零，`available` 回到 1,000,000）后再次运行：ERROR 0，WARN 0。

### 自动化测试

`tests/integration/session_timeout_test.go`：

- 默认配置下连接带上两个会话变量。
- 经一个可「静默」的 TCP 代理连接 MySQL，事务加锁后代理停止转发且不关闭连接，健康连接应在约 `session_wait_timeout`（测试中 2 秒）内拿到锁。去掉该设置时测试在 5 秒锁等待超时处失败。
