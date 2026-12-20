# 压测与容量评估报告（V0.5）

- 日期：2026-12-20
- 对应：[计划 §04 V0.5、§06 压测与容量评估](../reliable-trade-plan.md)
- 工具：[tests/load](../../tests/load/README.md)（支持多 SKU 轮询、P50/P95/P99/Max 延迟、达成 TPS、HTTP 状态码分布与逐笔数据库核对）

> [!NOTE]
> 本报告基于本地单节点 Docker Compose 与单实例 MySQL 8.4 实验环境实测，不把单节点或单实例数据库称为生产高可用。数据用于量化当前单体架构的吞吐上限、瓶颈位置与 4 核 8G 规格下的容量余量。

## 1. 业务假设与测试环境

### 1.1 业务假设（10,000 单/日）

按计划 §06 设定 10,000 单/日为基线业务模型：

| 维度 | 估算值 | 换算说明 |
| --- | --- | --- |
| 全天平均交易速率 | `0.12 笔/秒` | `10,000 / 86,400` |
| 白天 8 小时集中（80% 流量） | `0.28 笔/秒` | `8,000 / 28,800` |
| 常规高峰（约 10× 均值） | `3 笔/秒` | 约 `8.4 HTTP req/s` |
| 每笔交易请求模型 | `80%` 下单→创建支付→模拟支付回调（3 次 HTTP）；`20%` 下单→取消（2 次 HTTP） | 平均每笔交易 `2.8` 次写事务型 HTTP 请求 |

### 1.2 实测环境与配置

| 项目 | 规格 / 配置 |
| --- | --- |
| 宿主机 | Intel Core i7-14700KF（20 物理核 / 28 逻辑线程），31.8 GiB RAM（Docker Desktop 内存上限 15.52 GiB） |
| 应用实例 | 单进程 `cmd/server`（`RT_LOG_LEVEL=warn`，`RT_MYSQL_MAX_OPEN_CONNS=50`，`RT_MYSQL_MAX_IDLE_CONNS=25`，`session_wait_timeout=20s`，`lock_wait_timeout=5s`） |
| 中间件 | 单副本 Docker Compose：MySQL 8.4（`READ-COMMITTED`，开启 `ROW` Binlog 与 `sync_binlog=1`）、Redis 7.4（AOF）、RabbitMQ 4.1 |
| 测试夹具 | 独立租户 `rt-cap-464254`（`tenant_id=130`），10 个均衡商品（`CAP-01`～`CAP-10`）+ 1 个热点商品（`CAP-HOT`），各 20,000 初始库存 |

## 2. 四档场景实测结果

本次设计 4 个递增及对比场景，全部使用 `tests/load run` 产生真实交易，随后执行 `summary`、`verify` 与 `cmd/reconcile`：

| 场景 | SKU 分布 | 目标速率 / 时长 / 并发上限 | 实际达成 TPS | 交易成功率 | HTTP 一次成功率 | 交易 P50 / P95 / P99（ms） | 单次 HTTP P50 / P95 / P99（ms） | HTTP 5xx | `verify` 逐笔核对 |
| --- | --- | --- | ---: | ---: | ---: | --- | --- | ---: | --- |
| 1. 持续负载（`sustained`） | 10 SKU 轮询 | 25/s · 45s · 32 | **25.00/s** | 100%（1,125/1,125） | 100%（3,150/3,150） | 58.8 / 117.8 / 164.2 | 20.2 / 45.8 / 77.9 | 0 | 1,125/1,125 匹配，0 差异 |
| 2. 峰值负载（`peak`） | 10 SKU 轮询 | 60/s · 30s · 64 | **59.88/s** | 100%（1,800/1,800） | 100%（5,040/5,040） | 88.3 / 146.6 / 180.9 | 30.2 / 58.0 / 91.5 | 0 | 1,800/1,800 匹配，0 差异 |
| 3. 突发尖峰（`burst`） | 10 SKU 轮询 | 120/s · 20s · 100 | **119.30/s** | 100%（2,400/2,400） | 100%（6,720/6,720） | 115.3 / 197.2 / 248.4 | 39.3 / 83.4 / 122.6 | 0 | 2,400/2,400 匹配，0 差异 |
| 4. 单热点竞争（`hotsku`） | 1 SKU（`CAP-HOT`） | 60/s · 20s · 64 | **30.37/s** | 54.6%（655/1,200）* | 100%（1,834/1,834） | 1,620.9 / 2,367.0 / 2,684.8 | 860.1 / 1,240.7 / 1,485.7 | 0 | 已发出 655/655 全部匹配，未发出 545 笔被客户端并发槽背压拒绝 |

> *注：场景 4 中客户端设置的并发上限为 64。当同一热点 SKU 行锁排队使单笔交易耗时升至 ~1.6s 时，64 个在途槽位饱和，客户端立即以 `max concurrent trades reached` 拒发后续 545 笔；已进入服务端的 655 笔交易（1,834 次 HTTP 请求）全部返回 200/201，无 500、无 503 死锁、无脏数据。

## 3. 资源占用与全量对账

全部四档压测（累计成交 **5,980 笔订单**，处理 **16,744 次写事务型 HTTP 请求**）结束后的瞬时观测：

### 3.1 应用与中间件资源

| 组件 | 实测内存（RSS / MemUsage） | 关键指标 / 备注 |
| --- | --- | --- |
| `cmd/server`（单实例） | **38.5 MiB**（`40.39 MB`） | `go_goroutines=42`，`rt_order_create_total{result="success"}=5980` |
| MySQL 连接池（`MaxOpen=50`） | — | 累计 `go_sql_wait_count_total=2,235`，`go_sql_wait_duration_seconds_total=258.04s`（主要来自 `burst` 与 `hotsku` 高并发排队） |
| MySQL 8.4 容器 | **540.4 MiB** | 稳态后回落，默认 InnoDB Buffer Pool |
| RabbitMQ 4.1 容器 | **109.0 MiB** | 含管理插件 |
| Redis 7.4 容器 | **4.45 MiB** | 启用 AOF |

### 3.2 对账核验

压测结束后立即对测试租户执行只读对账：

```text
cmd/reconcile -tenant 130 -since 2h -dry-run
检查：租户 1，订单 5980，SKU 11
结果：ERROR 0，WARN 0
```

全部 5,980 笔订单（含 4,784 笔 `PAID`、1,196 笔 `CANCELLED`）、11 个 SKU 的库存守恒及状态日志均零差异。

## 4. 瓶颈分析与容量评估

### 4.1 瓶颈定位

对比场景 2（`peak`，10 SKU @ `60/s`）与场景 4（`hotsku`，1 SKU @ `60/s`）：

- **10 SKU 均衡分布**下，单实例 `server` + 单副本 MySQL 8.4 可稳定承载 **119.3 笔/秒（约 334 req/s）**，HTTP P99 仅 `122.6ms`，且零 5xx；
- **单热点 SKU** 下，同一行 `inventories` 在下单预扣（`Reserve`）、支付确认（`Confirm`）与取消释放（`Release`）三个事务中串行争抢 InnoDB 排他行锁，且每次提交触发 `sync_binlog=1` 刷盘，导致**单 SKU 吞吐天花板锁定在 ~30 笔/秒**（同等 `60/s` 速率下 HTTP P99 放大 **16 倍**：`91.5ms → 1,485.7ms`）。

结论：**当前模块化单体的第一瓶颈是 MySQL 单行库存 InnoDB 行锁串行化，而不是 Go HTTP 服务 CPU 或内存**。

### 4.2 4 核 8G 规格容量评估与建议

| 评估项 | 结论与建议 |
| --- | --- |
| **10,000 单/日业务余量** | 日均 `0.12 笔/秒`、常规高峰 `3 笔/秒`。即使将本地高性能桌面 CPU 的实测吞吐保守折算至 4 核 8G 云主机/K3s 节点（按 1/3 折算），多 SKU 场景仍可稳定承载 `35–40 笔/秒`（超过日均 **300×**、常规高峰 **10×** 以上）。 |
| **内存预算（4 核 8G）** | 实测 `server` ×2（约 `80–160 MiB`）+ `worker` ×1（约 `50 MiB`）+ MySQL（建议 `limits 2 GiB`，`innodb_buffer_pool_size=1G`）+ Redis（`256 MiB`）+ RabbitMQ（`512 MiB`）+ Prometheus（`512 MiB`）合计约 **3.5–4 GiB**，8 GiB 内存环境余量充足。 |
| **数据库连接池建议** | 2 个 `server` 副本 + 1 个 `worker` 副本时，每 `server` 保持默认 `max_open_conns=20`（总连接 ≤ 60，远低于 MySQL 默认 `max_connections=151`）；突发并发高时可调至 `30–40`。 |
| **热点 SKU 演进触发条件** | 当单一爆款 SKU 峰值超过 **20 笔/秒**（接近实测 30 笔/秒单行锁上限）时，再引入库存分桶（同一 SKU 拆为 `N` 行分段库存，随机/哈希扣减）或限流削峰；在万级日订单常规电商分布下无需提前复杂化。 |
| **高可用边界** | 单节点 K3s 与单实例 MySQL 仅用于容量与可靠性实验；生产级高可用需要多可用区集群、MySQL 主从/高可用切换、异地 Binlog 归档与独立压测机（避免客户端与服务端争抢 CPU）。 |

## 5. 复跑命令

```bash
# 示例：多 SKU 均衡持续压测 + 核对 + 对账
go run ./tests/load run \
  -url http://127.0.0.1:8080 -tenant <tenant_code> \
  -sku CAP-01,CAP-02,CAP-03,CAP-04,CAP-05,CAP-06,CAP-07,CAP-08,CAP-09,CAP-10 \
  -run-id cap-sustained-01 -rate 25 -duration 45s -inflight 32 -cancel-every 5 \
  -journal tmp/sustained.jsonl

go run ./tests/load summary -journal tmp/sustained.jsonl
go run ./tests/load verify -journal tmp/sustained.jsonl -run-id cap-sustained-01 -tenant-id <tenant_id>
go run ./cmd/reconcile -tenant <tenant_id> -since 2h -dry-run
```
