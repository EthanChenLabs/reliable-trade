项目名：reliable-trade \| 计划版本：1.1 \| 2026-12-09

# 01 项目定位与边界

以日订单万级的模拟交易业务为载体，构建可复现的 Go 云原生工程实验项目。重点不是商城功能数量，而是发布不中断、交易正确、故障可恢复以及架构可演进。面向后端开发者、平台工程师和学习生产级系统设计的读者。

第一阶段采用模块化单体，多 Pod 部署；不提前引入微服务、Kafka、服务网格、分库分表或真实支付。订单规模是设计场景，不是已经验证的吞吐承诺。

# 02 技术栈（第一阶段冻结）

| 类别               | 选型                                                     |
|--------------------|----------------------------------------------------------|
| 语言 / HTTP / ORM  | Go / Gin / GORM + 原生 SQL                               |
| 数据 / 缓存 / 消息 | MySQL 8.4 LTS（现有 8.0 可用于实验）/ Redis / RabbitMQ   |
| 迁移 / 配置 / 日志 | golang-migrate / 环境变量与配置文件（可选 Viper）/ slog  |
| 部署 / 流量        | Docker / Compose / K3s 或 Kubernetes / 支持灰度的网关    |
| 可观测 / 测试      | Prometheus、Grafana、OpenTelemetry / k6 / Go testing     |
| 渐进式发布         | Argo Rollouts；后续按需接入 Argo CD                      |
| 后续拆分           | gRPC；Kratos 可选，Kafka 仅在 CDC 或事件流需求明确时引入 |

# 03 MVP 业务范围

用户与租户：注册、登录、JWT 鉴权、租户隔离。商品与库存：查询、预扣、确认、释放。订单：创建、取消、查询、状态机。支付：模拟支付、回调、退款。对账：订单、支付、库存一致性检查。暂不开发完整前端，使用 API、脚本与演示数据。

# 04 开发路线与发布里程碑

以下工期按个人业余开发估算，以每周 8–12 小时为假设（每阶段约 30–45 小时）；实际以验收为准，不是承诺日期。各阶段以退出条件达成为准，未达成则顺延，不压缩验收。

| 阶段 / 预计      | 交付物与退出条件                                                                               |
|------------------|------------------------------------------------------------------------------------------------|
| V0.1a · 第1–3周  | 模块化单体骨架、数据模型（含租户隔离）、Compose 一键启动；下单→预扣→模拟支付→确认的交易闭环跑通。私有开发。 |
| V0.1b · 第4–6周  | 事务边界、唯一幂等键、状态机约束、支付回调幂等；集成测试与对账脚本，CI 执行 go test ./...。私有开发。 |
| V0.2 · 第7–10周  | 镜像、K8s 清单、健康探针、优雅退出、滚动更新、手动回滚；持续下单演示及对账。退出条件含第 07 节全部公开门槛，满足后首次公开。 |
| V0.3 · 第11–14周 | 双版本、权重及租户固定分流、Prometheus 指标；Argo Rollouts 与故障自动中止。 |
| V0.3+ · 第15–16周 | 三分钟灰度回滚演示视频、中英文 README、技术文章；重点推广。 |
| V0.4 · 第17–21周 | Expand/Contract 数据库迁移、Outbox、MQ 重试/死信/幂等、Redis 降级、恢复手册。 |
| V0.5 · 第22–26周 | 压测报告、故障注入、资源和容量评估、备份恢复及高可用实验。 |
| V1.0 · 后续      | 独立服务拆分、RPC、数据归属与迁移、跨服务一致性、旧系统迁移演示；稳定版本与完整文档。 |

# 04.1 租户隔离方案

第一阶段采用共享库共享表：所有业务表带 tenant_id（非空、参与联合唯一键与主要索引，如 (tenant_id, order_no)、(tenant_id, idempotency_key)）。tenant_id 只从已鉴权的 JWT 中取得，不接受请求参数传入；仓储层统一注入租户条件，禁止无租户条件的业务查询，并以集成测试覆盖跨租户访问。灰度"租户固定分流"按 JWT 中的租户 ID 在网关层哈希或白名单路由。独立 schema / 独立库留到 V1.0 数据归属阶段再评估，届时记录 ADR。

# 05 发布与回滚设计

接入层：ALB/SLB（云环境可选）→ Ingress/Gateway → Stable / Canary → 共享兼容的 MySQL、Redis、RabbitMQ。单体内部按 user、order、payment、inventory 模块划分；API 与异步 worker 可按需独立运行。

滚动更新：maxUnavailable=0，maxSurge=1；startup/readiness/liveness 探针；SIGTERM 后停止接收新任务，等待在途 HTTP 与 MQ 消费，事务提交后 ACK，再释放连接。预留额外 Pod 容量。

灰度：内部验证 → 5% → 20% → 50% → 100%，每阶段结合最低订单样本量、技术与业务指标判断；交易优先使用经鉴权的租户固定分流。旧版本保留足够容量，支付回调与 MQ 也须兼容。

回滚：停止异常路径或灰度扩量，切回稳定流量，再回退镜像与配置，并同步 GitOps 期望状态。数据库采用扩展、双写兼容、回填、读切换、延后收缩；已提交的交易通过对账与补偿处理，不直接整库回退。

# 06 验收与故障演练

| 场景                      | 验收要求                                                                  |
|---------------------------|---------------------------------------------------------------------------|
| 持续交易时滚动更新        | 记录发布前后请求成功率、P99、订单总数；无确认的发布引起的交易丢失或重复。 |
| 新版本启动失败 / Pod 被杀 | 稳定版本继续服务；验证自动恢复与在途请求处理。                            |
| 灰度业务异常              | 注入 5xx 或金额异常；中止扩量，恢复稳定路由并对账。                       |
| 重复支付回调 / MQ 重投    | 唯一键、状态机和消费幂等生效；无重复扣减或支付。                          |
| 数据库新旧版本共存        | 双版本读写及回滚测试通过，回填结果一致。                                  |
| Redis / MQ 故障           | 可控降级或持久化待处理；恢复后补偿、对账，无静默丢失。                    |
| 备份与恢复                | 隔离环境验证备份及 Binlog 时间点恢复，记录实际 RTO/RPO。                  |

初始灰度阈值（待验证）：5xx 持续超过 1%、P99 超过基线 2 倍、订单成功率下降超过 1 个百分点则暂停或回滚；确认金额错误、重复扣款时立即止损。低样本量不得自动判定发布成功。

压测：以 10,000 单/日为业务假设，设计峰值、持续负载和突发场景；记录机器规格、并发数、请求模型、吞吐、延迟、错误率及对账结果。先在现有 4 核 8G 环境测试，不把单节点 K3s 或单实例数据库称为生产高可用。

# 07 GitHub 开源门槛

V0.2 公开前必须具备（作为 V0.2 退出条件，未全部满足不公开）：README（项目定位、架构图、快速开始、已知限制）、可运行示例配置、LICENSE、可复现升级/回滚脚本、CI 测试、模拟交易数据、至少一份演练报告。不得提交公司代码、真实业务数据、账号密钥或生产配置。

许可证采用 MIT（已确定，见仓库 LICENSE；发布前确认依赖许可证兼容性和代码权属）；采用 SemVer，V0.x 明确实验性质，V1.0 代表约定的稳定里程碑，不宣称已通过真实生产验证。

V0.3 宣传材料：中英文 README、三分钟灰度回滚演示、技术文章、架构决策记录。后续以 Issue、Roadmap、Release Notes 持续公开演进。

# 08 仓库结构与执行规范

建议目录（具体包名随实现调整）：

cmd/server/、cmd/worker/ 应用入口

internal/user/、order/、payment/、inventory/ 业务模块

internal/platform/ 数据库、缓存、MQ、日志、监控

api/、configs/、migrations/ 契约、示例配置、SQL 迁移

deploy/compose/、k8s/、rollouts/ 部署与发布清单

tests/integration/、load/、chaos/ 自动化验证

docs/architecture/、adr/、runbooks/、reports/ 技术文档

.github/workflows/、README.md、LICENSE、SECURITY.md

# 09 首周任务清单

☑ 创建私有 Git 仓库（EthanChenLabs/reliable-trade），项目名定为 reliable-trade，许可证 MIT，README 初稿。

☑ 定义订单、支付、库存状态机，按第 04.1 节落实 tenant_id 设计，绘制 ER 图（见 docs/architecture/，租户决策见 ADR 0001）。

☑ 初始化 Gin 模块化目录、配置、日志、迁移与 Compose（见 README 快速开始）。

☑ 完成下单事务、库存预扣、唯一幂等键与模拟支付回调（超时关闭任务与退款执行随后补上）。

☑ 编写集成测试与对账脚本；CI 执行 go test ./...（对账见 [docs/architecture/reconciliation.md](architecture/reconciliation.md)）。

☑ 记录 ADR：为什么单体、MySQL、RabbitMQ（见 [ADR 0002](adr/0002-modular-monolith-mysql-rabbitmq.md)）；创建 V0.2 里程碑（见 [GitHub Milestone V0.2](https://github.com/EthanChenLabs/reliable-trade/milestone/1)，含超时关闭、退款执行、登录等 V0.1 遗留项）。

# 10 参考资料与决策说明

Kubernetes Deployment：https://kubernetes.io/docs/concepts/workloads/controllers/deployment/  
Argo Rollouts：https://argoproj.github.io/argo-rollouts/  
RabbitMQ Confirms：https://www.rabbitmq.com/docs/confirms  
MySQL：https://dev.mysql.com/doc/  
SemVer：https://semver.org/

工期、灰度阈值为建议（许可证已确定为 MIT），尚未由项目维护者确认。当前文档为开发计划，并非已实现或已压测的系统；未创建公开仓库。
