# 演练报告：K8s 下的优雅退出与探针（#10）

- 日期：2026-12-12
- 对应 issue：[#10](https://github.com/EthanChenLabs/reliable-trade/issues/10)；验收标准见计划 §06 第 2 行「新版本启动失败 / Pod 被杀」
- 结论：Pod 正常删除、滚动重启、带负载升级、新版本启动失败、镜像拉取失败五个场景下，持续下单负载**零失败请求**；进程被强杀时只出现可重试的连接错误，按同一幂等键重试后全部成功且无重复下单；MySQL 不可用时 readiness 失败、liveness 未误杀。演练后对账 ERROR 0 / WARN 0。演练中发现两个问题，一个已在本次修复，一个记为后续工作。

## 环境

| 项目 | 说明 |
|---|---|
| 集群 | 单节点 K3s v1.35.0（运行在 Docker 容器内，4 vCPU / 15 GiB），按 `deploy/k8s/deploy.sh` 部署 |
| 副本 | server ×2、worker ×1；MySQL 8.4、Redis 7.4、RabbitMQ 4.1 各 1 副本 |
| 配置差异 | 为在演练时长内触发超时关单：`RT_ORDER_PAY_TIMEOUT=30s`、`RT_ORDER_EXPIRY_SCAN_INTERVAL=3s`；场景 7 起 `RT_LOG_LEVEL=warn`（降低日志量，避免日志轮转丢失 5xx 记录）。其余同 `deploy/k8s/config.yaml` |
| 退出时序 | `terminationGracePeriodSeconds=35` ≥ preStop 3s + server 摘流 3s + 关闭超时 20s；worker 为 preStop 3s + 20s + 取消后等待 5s |
| 负载 | 集群内单个 Pod，8 个并发循环，经 `server` Service 访问。每轮下单 1 件，随后三选一：取消、发起支付并发送模拟成功回调、不支付（留给 worker 超时关单）。HTTP keep-alive，客户端超时 10s；连接错误或 502/503/504 时用**同一幂等键**重试，最多 8 次。约 300–400 次下单/秒 |

负载工具为演练临时程序，未提交；持续负载工具由 [#12](https://github.com/EthanChenLabs/reliable-trade/issues/12) 正式提供。

## 结果

计数为负载工具在场景前后两次快照之差。

| # | 场景 | 操作 | 结果 |
|---|---|---|---|
| 1 | Pod 正常删除 | `kubectl delete pod`（server 之一） | 0 失败、0 重试。Pod 6.9 秒内退出 |
| 2 | 滚动重启 | `kubectl rollout restart deploy/server` | 0 失败、0 重试，13.7 秒完成。时序见下 |
| 3 | 带负载升级 | `deploy.sh` 发布新镜像（含迁移 Job） | 0 失败、0 重试 |
| 4 | server 进程被强杀 | 在节点上 `kill -9` 容器主进程 | 5 次连接错误（cancel 1、支付回调 4），重试全部成功，无放弃。1 次发起支付的重试返回 200 + 幂等重放（首次请求已提交），未产生重复支付单。容器 25 秒内重启并就绪 |
| 5 | worker 正常退出 / 被强杀 | `kubectl delete pod`；另做一次 `kill -9` | 正常退出：收到 SIGTERM 后 0.35 秒内跑完当前批次（100 单）再退出，探针在此期间保持可用。强杀：中断的单笔关单事务由 MySQL 回滚，新 Pod 接着扫描，对账无异常 |
| 6 | MySQL 全部不可用 | `kubectl scale sts/mysql --replicas=0`，持续 57 秒 | server ×2、worker 均变为 0/1 未就绪，**重启次数不变**（liveness 未误杀）。MySQL 恢复后 server 8 秒内重新就绪。期间请求失败属预期（无可用副本） |
| 7 | 单个 server 与 MySQL 断开 | 在一个 server Pod 的网络命名空间里拒绝发往 3306 的流量，40 秒 | 修复前（未加 `CloseWhenUnready` 的镜像）：40 秒内 32,276 次 500，成功下单仅 1,358。修复后：故障 Pod 上的 500 在约 1 秒内停止（共 1,529 次），之后不再收到业务请求。见「发现 1」「发现 2」 |
| 8 | 新版本启动失败 | `kubectl set env deploy/server RT_APP_SHUTDOWN_TIMEOUT=0s`（配置校验失败，进程退出） | 新 Pod CrashLoopBackOff，两个旧副本持续服务，**0 失败**。`kubectl rollout undo` 后恢复 |
| 9 | 新版本镜像不存在 | `kubectl set image ... :does-not-exist` | 新 Pod ErrImagePull，旧副本持续服务，**0 失败**。`rollout undo` 恢复 |

场景 2 中一个旧 Pod 的日志时序（UTC）：

```
09:38:11.28  最后一个业务请求（kubelet 已开始 preStop，Endpoint 已摘除，新连接不再进入）
09:38:14.03  preStop 3s 结束，收到 SIGTERM，进入摘流
09:38:14.83  /readyz → 503 draining
09:38:17.03  摘流 3s 结束，http.Server.Shutdown，无在途请求，立即退出
```

### 对账

停止负载并等待 worker 关完超时订单后运行 `cmd/reconcile`：

```
检查：租户 1，订单 263963，SKU 3
结果：ERROR 0，WARN 0
```

数据核对：已支付 87,976 = 预占 CONFIRMED 87,976 = 成功支付单 87,976 = 库存扣减量（1,000,000 − 912,024）；预占 RELEASED 175,987 = 取消 87,985 + 超时关闭 88,002；`reserved` 为 0，无 PENDING_PAYMENT 遗留。

## 发现与处理

### 发现 1：readiness 失败后，已建立的 keep-alive 连接仍打到故障 Pod（已修复）

readiness 失败只让 Service 不再把**新连接**分给该 Pod，客户端已有的 keep-alive 连接不受影响。场景 7 修复前，故障 Pod 一直以极快的 500 响应这些连接，负载工具的循环被它占满，整体成功下单几乎停滞。场景 6（两个副本都故障）中同样看到未就绪 Pod 持续返回 500。

处理：`health.Checker` 记录最近一次就绪检查的结果，新增中间件 `CloseWhenUnready`：未就绪（依赖失败或停机摘流）时给响应加 `Connection: close`，客户端在当前响应后重连，经 Service 落到就绪副本。不额外发起依赖检查。

### 发现 2：Pod 与 MySQL 网络中断时，中断的事务在 MySQL 侧继续持有行锁（已由 #28 修复）

场景 7 中，故障 Pod 断网瞬间正在执行的事务在 MySQL 侧没有收到断开信号，会话和事务保持打开，持有热点 SKU 的 `inventories` 行锁。健康 Pod 上同一 SKU 的下单因此等锁，客户端 10 秒超时后返回 500（健康 Pod 共 30 次），worker 的关单事务等待 50 秒后报 `Lock wait timeout exceeded`。网络恢复后 MySQL 重传收到 RST，才回滚该事务并释放锁。如果网络一直不恢复，持锁时间取决于 MySQL 的 `net_write_timeout` / `wait_timeout`（默认 8 小时）和 TCP 重传超时。

这不是退出流程的问题，不在 #10 范围内，已由 [PR #28](https://github.com/EthanChenLabs/reliable-trade/pull/28) 单独修复（会话级 `wait_timeout` 与 `innodb_lock_wait_timeout`，等锁超时返回 503），验证见 [2026-12-12-db-partition-row-locks.md](2026-12-12-db-partition-row-locks.md)。

### 其他观察

- 单个 worker 在无负载时关单约 50 单/秒（每单独立事务、同一热点 SKU）。演练负载下约有 1 分钟的关单积压，停止负载后约 2 分钟清空。不影响正确性，压测时（#12）应记录关单延迟。
- 数据库不可用时下单返回 500 `INTERNAL`。可考虑对连接类错误返回 503，便于客户端和网关区分可重试错误（PR #28 只把等锁超时和死锁改成了 503）。

## 本次代码改动

- `httpserver.Server`：优雅关闭超时后取消剩余请求的 context（`BaseContext`）并关闭连接，让其中的事务回滚而不是在连接池关闭时中断；返回错误。新增 `Serve(ctx, ln, timeout)` 便于测试。
- `cmd/worker`：收到 SIGTERM 后 `/readyz` 返回 503，`/healthz` 保持 200 直到任务全部退出，避免排空批次时被 liveness 误杀；超过关闭时限时先取消在途事务，再最多等 5 秒让其回滚，最后才关闭连接池，并以非零码退出。
- `health.Checker`：`Ready()` 与 `CloseWhenUnready()`，server 已挂载。
- 测试：在途请求在关闭期间完成且新连接被拒绝；超时后请求 context 被取消；未就绪 / 摘流 / 恢复时的 `Connection` 头。

## 复现要点

1. 按 `deploy/k8s/README.md` 部署本地镜像；如需超时关单，在 ConfigMap 中调短 `RT_ORDER_PAY_TIMEOUT`。
2. `devtool seed` 造数据，调大库存，`devtool token` 签发令牌，在集群内运行持续负载。
3. 依次执行上表操作，每个场景前后记录负载计数；强杀进程和断开 MySQL 需在节点上用 `crictl inspect` 取容器 PID，再 `kill -9` 或 `nsenter -t <pid> -n iptables -I OUTPUT -p tcp --dport 3306 -j REJECT --reject-with tcp-reset`。
4. 停止负载，等待超时订单关闭后运行 `cmd/reconcile`。
