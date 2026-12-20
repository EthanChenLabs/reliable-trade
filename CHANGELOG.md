# 更新日志

本文件记录项目的所有重要变更，格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。

## [Unreleased]

## [0.5.0] - 2026-12-20

V0.5.0 整合 V0.4 与 V0.5 全部可靠性工程交付与英文文档，详见 [v0.5.0 发布说明](docs/releases/v0.5.0.md)。

### 新增

- 中英文 README：新增英文 [README.en.md](README.en.md) 与顶部双语导航，更新 CI 发布标签规则支持 `v0.2.x`–`v0.9.x`。
- V0.5 故障注入套件与统一恢复总览：新增 `tests/chaos/`（可复用 TCP 故障代理支持正常/断连/黑洞/延迟模式，覆盖持续交易下 Redis 黑洞 + RabbitMQ 断连 + MySQL 瞬断三重复合故障自愈与双副本高可用摘流切换）；新增 [故障分诊与恢复总览](docs/runbooks/incident-recovery.md)与[复合故障演练报告](docs/reports/2026-12-20-chaos-fault-injection.md)。
- V0.5 压测与容量评估：`tests/load` 支持多 SKU 轮询、P50/P95/P99/Max 延迟、达成 TPS、HTTP 状态码分布与独立连接池；完成四档实测与 4 核 8G 容量评估，见 [压测与容量评估报告](docs/reports/2026-12-20-load-capacity-report.md)（#67）。
- V0.5 MySQL 逻辑备份与 Binlog PITR：Compose 与 K3s 清单显式启用 `ROW` Binlog、7 天过期与 UTC 时区；新增 `scripts/mysql-backup.sh` 与 `scripts/mysql-pitr-restore.sh`（支持按时间点与按精确位点恢复），见 [PITR 手册](docs/runbooks/mysql-backup-pitr.md)与[演练报告](docs/reports/2026-12-20-mysql-backup-pitr.md)（#66）。
- Outbox 与 RabbitMQ 业务消息可靠投递（#62）：新增纯 Expand 迁移 `000009_outbox_mq`（`outbox_events`、`mq_consumed_events`、`order_notifications`）；支付成功与退款申请同事务写入 Outbox，`mq.Conn.PublishConfirm` 启用 Publisher Confirm；定义统一消息信封与向后/向前兼容策略，消费端在单事务内写入 `(consumer, event_id)` 去重记录与业务副作用并在提交后手动 ACK；临时失败走独立延迟重试队列，不兼容版本与重试耗尽隔离至死信队列并支持 `devtool mq-replay` 安全查看与重放；导出 `rt_outbox_*`、`rt_mq_consumed_total` 指标与 `RTMQDeadLetters` 告警。详见 [Outbox/MQ 手册](docs/runbooks/outbox-mq.md)与[演练报告](docs/reports/2026-12-20-outbox-mq.md)。
- Redis 熔断降级与自动恢复：`internal/platform/cache` 新增带短超时与熔断器的客户端，Redis 启动不可用时不阻塞进程启动；`/readyz` 支持可选依赖检查（`AddOptional`），Redis 故障时保持 HTTP `200`（`status="degraded"`）不触发摘流；接入库存只读查询缓存（`GET /api/v1/inventories/:sku`）与认证分布式限流（`/v1/auth/*`、`/api/v1/auth/*`），故障时自动降级直连 MySQL / 单实例本地限流，恢复后自动切回；导出 `rt_redis_*` 指标并新增 warning 告警 `RTRedisDegraded`。详见 [Redis 恢复手册](docs/runbooks/redis-recovery.md)与[演练报告](docs/reports/2026-12-20-redis-degradation.md)。

## [0.3.0]

V0.3 增加网关灰度分流、Prometheus 指标与 Argo Rollouts 自动推进和中止。演练和升级说明见 [v0.3.0 发布说明](docs/releases/v0.3.0.md)。

### 新增

- 可启用 Argo Rollouts 接管 server。内部租户验证后按 Prometheus 指标自动推进 `5% → 20% → 50% → 100%`，异常中止时由 Gateway API 切回 stable（#48）。
- 实验环境可按比例向新下单请求注入 5xx、金额异常或延迟，用于持续交易下的灰度中止演练（#49）。
- 按租户固定分流：`scripts/canary.sh tenant allowlist` / `tenant hash` 通过租户路由代理验证 JWT，再按租户 ID 选择 stable 或 canary。中止会将白名单和哈希流量一并切回 stable（#46，ADR 0006）。
- 网关按权重分流 stable / canary：入口改用 Gateway API（`Gateway trade-gateway` + `HTTPRoute server`），K3s 上由自带 Traefik 实现（`deploy/k8s/gateway/k3s-traefik-gateway-api.yaml` 一次性启用），选型见 ADR 0005。新增 `server-stable`、`server-canary` 两组 Service；`TRACK=canary deploy.sh` 部署与 stable 共用清单的 `server-canary`；`scripts/canary.sh start|weight|status|abort|promote` 手动调整权重、中止和晋升，stable 保持原副本数。`rollback.sh` 第一步先把灰度流量切回 stable。演练报告见 `docs/reports/2026-12-13-gateway-canary-weights.md`（#45）。
- Prometheus 指标：server 在独立端口 `:9090/metrics`（`RT_METRICS_ADDR`）导出，worker 在 `-health-addr` 探针端口导出。包含 HTTP 请求数 / 延迟直方图 / 状态码（按路由模板），下单结果、支付与退款回调结果、超时关单数量与积压、退款执行结果，MySQL 连接池、锁冲突（503 BUSY）、RabbitMQ 连接状态；所有 `rt_*` 指标带 `version` 标签。清单见 `docs/architecture/metrics.md`（#42）。
- 集群内 Prometheus（`deploy/k8s/observability`，`kubectl apply -k` 部署）：单副本、2 GiB PVC、只读发现本命名空间 Pod，抓取 server `:9090` 与 worker `:8081`。记录规则按 `version` 计算 5xx 比例、P99、下单成功率与样本量，并以“除该版本外的其他版本”为基线；告警按计划 §06 初始阈值（5xx > 1%、P99 > 基线 2 倍、成功率低于基线 1 个百分点，持续 2 分钟，样本不足不判定）。可选 Grafana 预置看板。规则带 promtool 单元测试，CI 检查。说明见 `docs/runbooks/prometheus.md`（#44）。

### 变更

- 灰度期间 worker 保持稳定版本，server 晋升后再更新 worker。隔离环境验证了新旧版本的双向支付和退款回调、重投以及 worker 交接（#47）。见[共存演练](docs/reports/2026-12-13-version-coexistence.md)。
- 镜像发布工作流支持 `v0.3.x` 标签，使用标签原名推送 GHCR（#50）。
- 数据库连接类错误（拒绝连接、连接中断、`driver.ErrBadConn`、连接数已满 1040、服务端关闭、wait_timeout 断开 4031、超时等）不再返回 500 `INTERNAL`，改为 503 `DB_UNAVAILABLE` + `Retry-After: 2`，与锁冲突的 503 `BUSY` 区分；新增指标 `rt_db_unavailable_total{route}`。事务中途断连由服务端回滚，客户端用同一个 Idempotency-Key 重试只会得到一笔订单（集成测试覆盖断库与事务中途断连）（#43）。
- 版本化 ConfigMap：`deploy/k8s/config.yaml` 的内容存为不可变 ConfigMap `trade-config-<hash>`，server、worker、迁移 Job 和演示 Job 引用具体名称，不再改写共享的 `trade-config`。发布失败时旧副本重启仍加载旧配置；配置校验错误在迁移 Job 这一步拦下，不改动应用。`upgrade.sh` / `rollback.sh` 和发布记录随之调整：回滚把 Pod 模板切回旧配置名（已回收时按记录重建），`kubectl rollout undo` 也会回到旧配置。发布成功后回收未被 Deployment、ReplicaSet、未结束的 Job 和发布记录引用的配置，另保留最新 5 份（`CONFIGS_KEEP`）；旧的共享 `trade-config` 在无人引用后自动删除（#41）。

### 修复

- 灰度收尾和回滚会在同一个 Pod 模板补丁里更新 Deployment 的镜像和配置，确保 worker 切换到目标版本（#49）。

## [0.2.1] - 2026-12-13

V0.2 里程碑收尾版本，计划作为仓库首次公开时的版本。镜像 `ghcr.io/ethanchenlabs/reliable-trade:v0.2.1` 在推送标签后由 CI 发布；日期以实际打标签当天为准。发布说明见 [docs/releases/v0.2.1.md](docs/releases/v0.2.1.md)。

### 新增

- 持续下单负载客户端（`tests/load/`）：按固定速率下单并模拟支付或取消，使用稳定的幂等键和渠道流水号重试，输出分阶段交易成功率、HTTP 成功率、P99，并逐笔比对客户端记录与 MySQL 中的订单、支付、回调和状态日志（#12）。
- K3s 持续交易下的升级与回滚演练报告（`docs/reports/2026-12-13-sustained-trade-release.md`）：3 笔/秒持续 190 秒，570 笔交易逐笔匹配，升级后、回滚后、负载结束后三次对账均为 ERROR 0、WARN 0（#13）。
- 双租户一键模拟交易与对账：镜像新增 `/app/demo`，`scripts/demo.sh compose|k8s` 初始化两个虚构租户的商品与库存，经注册/登录 API 创建账号并生成支付和取消订单，再按租户对账；示例配置放在 `configs/`，指南见 `docs/runbooks/demo.md`（#15）。
- `SECURITY.md`（通过 GitHub 私密渠道报告漏洞）；PR、main 和发布标签均执行 Gitleaks 扫描，失败会阻止 `test` 汇总检查与镜像发布；镜像随附 Go 依赖的许可证与声明（`scripts/collect-image-licenses.sh`）。公开前核对记录见 `docs/reports/2026-12-13-release-security.md`（#16）。

### 变更

- README 重写：项目定位、两张架构图（模块部署、镜像发布流程）、Compose 与 K3s 快速开始、完整的注册→下单→模拟支付→对账示例、已知限制；配置与联调细节移到 `docs/runbooks/local-development.md`（#14）。
- CI：纯 Markdown 的 PR 和 main 合并只做 `git diff --check` 与密钥扫描，跳过 Go 测试和镜像构建/发布；版本标签始终走全量；publish 仅在 build 成功时执行；PR 新提交会取消同一 PR 的旧运行，main 与标签的运行不会被取消。汇总检查名仍为 `test`。

### 修复

- 推送版本标签时 `docs` job 被跳过，跳过状态沿 `needs` 链传到 `publish`，导致标签镜像不推送到 GHCR（#36 引入）。`publish` 改为 `!cancelled()` 下判断 `test` 与 `build` 均成功。

## [0.2.0] - 2026-12-12

首个带版本号的镜像 `ghcr.io/ethanchenlabs/reliable-trade:v0.2.0`，供 V0.2 压测与回滚演练使用。V0.2 里程碑尚未完成（压测、演练报告与公开门槛 #12–#17 仍在进行），本版本不是公开发布。

### 新增

- 升级与手动回滚脚本（`scripts/upgrade.sh`、`scripts/rollback.sh`）及 [Runbook](docs/runbooks/rollback.md)：发布锁、发布记录（镜像 + 配置 + 迁移版本）、发布后对账 Job；回滚恢复镜像与 `trade-config`，数据库迁移不回退。镜像增加 `/app/reconcile`。CI 检查迁移只做 Expand（`TestMigrationsAreExpandOnly`）。演练报告见 `docs/reports/2026-12-12-upgrade-rollback.md`。
- K8s 优雅退出与探针演练报告（`docs/reports/`）。server 未就绪时响应带 `Connection: close`，keep-alive 客户端会换到就绪副本；关闭超时后取消剩余请求让事务回滚。worker 停机期间保持 `/healthz` 可用、`/readyz` 返回 503，超时后等待被取消的事务回滚再关闭连接池。
- 单节点 K3s 部署清单与一键脚本，包含持久化中间件、发布前迁移 Job、滚动更新和健康探针。worker 可通过 `-health-addr` 单独开启健康检查。
- CI 构建并扫描部署镜像，按 main 提交 SHA 或 `v0.2.x` 发布到 GHCR。可通过 `/healthz` 的 `version` 核对部署与回滚版本。
- 模拟全额退款。用户可提交退款申请，worker 处理用户退款和迟到支付退款。支持签名回调、重复投递、退避重试、中断恢复、退款对账和 `devtool mockrefund`。启动新版前先应用迁移 000008。
- Worker 分批关闭超时未支付订单，同事务关闭待支付单、释放库存预占、记录 `TIMEOUT`。支持多副本并发和退出时等待当前批次。新增 `order.expiry_scan_interval`（默认 10 秒）与 `order.expiry_batch_size`（默认 100）。
- 初始化项目目录结构
- 核心状态机、数据模型（ER 图）与 ADR 0001（共享表多租户）
- Gin 模块化单体骨架：`cmd/server`、`cmd/worker`、`cmd/migrate`，user / order / payment / inventory 模块占位
- 配置加载（默认值 → YAML → `RT_*` 环境变量）、slog 结构化日志、请求 ID、访问日志、panic 恢复
- `/healthz` 与 `/readyz`（检查 MySQL、Redis、RabbitMQ），SIGTERM 优雅退出与摘流等待
- 租户上下文与 GORM 强制租户条件（`tenant.Scope`）
- golang-migrate 数据库迁移（12 张表，对应数据模型文档）
- Docker Compose 一键启动（MySQL 8.4、Redis 7.4、RabbitMQ 4.1）、Dockerfile、Makefile、CI（gofmt / vet / test）
- ADR 0002：第一阶段采用模块化单体 + MySQL + RabbitMQ
- 下单事务：订单、明细、库存预扣（条件更新防超卖，按 product_id 顺序加锁）、预占记录、状态日志同事务提交
- 幂等键：`Idempotency-Key` 必填，`(tenant_id, idempotency_key)` 唯一 + 请求指纹（迁移 000006 新增 `orders.request_hash`）
- 订单取消（释放库存、关闭待支付支付单）、订单查询、库存查询
- 发起支付与模拟支付渠道回调：HMAC 签名、`payment_callbacks` 去重、金额校验、迟到支付自动创建退款单
- JWT（HS256）鉴权中间件：租户与用户只来自令牌
- 注册和登录支持按租户编码查找账户、bcrypt 密码哈希和 HS256 令牌签发。新增 `RT_AUTH_TOKEN_TTL`（默认 1 小时）、单实例 IP 限流及使用登录令牌的跨租户集成测试。
- `cmd/devtool`：造数据、签发令牌、模拟渠道回调（可重复投递）
- 集成测试（真实 MySQL）：幂等重放、并发同键、防超卖、重复回调、取消与支付竞争、跨租户 404；CI 增加 MySQL 服务
- 对账：`internal/reconcile` + `cmd/reconcile`，校验订单 / 支付 / 预占 / 库存 / 状态日志的一致性，结果写入 `reconciliation_runs` / `reconciliation_issues`；退出码 2 表示有 ERROR 级问题
- 迁移 000007：对账扫描用索引 `orders (tenant_id, created_at)`、`payment_callbacks (result, received_at)`
- 集成测试补齐：对账注入故障逐项检出、窗口与分页、全租户运行、混合并发负载（下单 / 支付 / 重投 / 失败重试 / 取消 / 竞争 / 迟到支付）结束后对账只剩迟到支付；原有并发与回调测试结束时也跑一次对账

### 修复

- server / worker 与 MySQL 网络中断时，断掉的事务在 MySQL 侧继续持有热点库存行锁（默认最长 8 小时），健康实例同一 SKU 下单全部超时：连接建立时设置会话级 `wait_timeout`（`mysql.session_wait_timeout`，默认 20 秒），服务端在会话空闲超时后断开并回滚遗留事务；会话级 `innodb_lock_wait_timeout`（`mysql.lock_wait_timeout`，默认 5 秒）让等锁请求尽早失败，锁等待超时 / 死锁返回 503 `BUSY` 与 `Retry-After: 1`（事务已整体回滚，可原样重试）。`mysql.conn_max_idle_time` 默认改为 8 秒，且须不超过 `session_wait_timeout` 的一半，本机若设置了 `RT_MYSQL_CONN_MAX_IDLE_TIME` 需同步调整。演练见 `docs/reports/2026-12-12-db-partition-row-locks.md`
- RabbitMQ 重启或网络中断后 server / worker 不会重连，`/readyz` 一直报 rabbitmq 失败直到手动重启进程：`mq.Conn` 改为后台监控连接并按指数退避（带抖动，`rabbitmq.reconnect_min` / `reconnect_max`，默认 500ms / 30s）自动重连，恢复后 `/readyz` 自动转为就绪；新增 `Consume`（断线后自动重建 channel 并重新声明、订阅）与 `Publish`（channel 失效自动重开），供后续消费者 / 发布者使用。测试通过可切断的 TCP 代理模拟 broker 宕机与恢复，CI 增加 RabbitMQ 服务。MySQL（database/sql 连接池）与 Redis（go-redis 连接池）本身会重建连接，已用真实重启验证无需改动
- 取消订单与并发下单在库存预占表上死锁（混合负载测试复现）：释放 / 确认预占改为只按主键加锁，不再对 `(tenant_id, order_id)` 二级索引加 next-key 锁

[Unreleased]: https://github.com/EthanChenLabs/reliable-trade/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/EthanChenLabs/reliable-trade/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/EthanChenLabs/reliable-trade/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/EthanChenLabs/reliable-trade/releases/tag/v0.2.0
