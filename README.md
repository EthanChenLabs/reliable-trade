# reliable-trade

High-reliability transaction system built with Go and Kubernetes.

> 基于 Go 与 Kubernetes 的高可靠交易系统实验项目（项目简介待补充）

## 目录结构

```
reliable-trade/
├── cmd/
│   ├── server/        # HTTP API 入口（Gin）
│   ├── worker/        # 后台任务入口（订单超时关闭、模拟退款）
│   ├── migrate/       # 数据库迁移（迁移文件内嵌在二进制中）
│   ├── devtool/       # 本地联调：造数据、签发 JWT、模拟支付渠道回调
│   └── reconcile/     # 对账脚本（只读；订单 / 支付 / 库存一致性）
├── internal/
│   ├── app/           # 依赖装配、模块接口
│   ├── user/ order/ payment/ inventory/   # 业务模块
│   ├── reconcile/     # 对账检查（不复用业务模块代码，按文档不变量直接查库）
│   └── platform/      # config、logger、database、cache、mq、httpserver、health、tenant、auth、idempotency、migrator
├── migrations/        # golang-migrate SQL 迁移（MySQL 8.4，tenant_id 共享表）
├── configs/           # 示例配置
├── deploy/compose/    # 本地 Docker Compose
├── deploy/k8s/        # 单节点 K3s 实验环境
├── tests/integration/ # 集成测试（真实 MySQL；设置 RT_TEST_MYSQL_DSN 后运行）
└── docs/              # 规划、架构（状态机、ER 图）、ADR
```

## 快速开始

需要 Docker（含 Compose v2）；本机开发另需 Go 1.26+。

```bash
# 一键启动 MySQL、Redis、RabbitMQ，执行迁移，再启动 server 与 worker
make up                       # 等价于 docker compose -f deploy/compose/docker-compose.yml up -d --build

curl localhost:8080/healthz   # 存活，含构建版本，例如 {"status":"ok","version":"dev"}
curl localhost:8080/readyz    # 就绪：{"status":"ok","checks":{"mysql":"ok","rabbitmq":"ok","redis":"ok"}}

make logs                     # 查看日志
make down                     # 停止（make down ARGS=-v 同时清空数据卷）
```

本机运行 Go 进程、中间件仍用 Compose：

```bash
make up && docker compose -f deploy/compose/docker-compose.yml stop server worker
make run-server               # 默认配置即连接 127.0.0.1 上的 MySQL / Redis / RabbitMQ
make run-worker               # 另开终端，使用同一套连接配置
make test                     # 单元测试
make test-integration         # 集成测试（下单、幂等、防超卖、重复回调、取消与支付竞争、对账、混合并发负载）
```

配置优先级：默认值 → 配置文件（`-config` 或 `RT_CONFIG`，示例见 [configs/config.example.yaml](configs/config.example.yaml)）→ 环境变量（`RT_MYSQL_DSN`、`RT_LOG_LEVEL` 等）。Compose 中的账号密码仅用于本地开发，可在 `deploy/compose/.env` 覆盖。

迁移命令：`go run ./cmd/migrate up | down N | version | force V`。

## 注册和登录

启动服务并完成迁移后，在仓库根目录运行下列 Bash 示例（需要 Go、curl 和 jq）。按本机 MySQL 端口配置 `RT_MYSQL_DSN`。种子数据中的 `demo@example.com` 仅供调试，不可登录。请在已有的 `demo` 租户里注册新用户。

```bash
go run ./cmd/devtool seed
API=http://127.0.0.1:8080/api/v1
read -rsp '输入本地演示密码（8–72 字节） ' PASSWORD && echo
credentials() {
  printf '%s' "$PASSWORD" | jq -Rs '{tenant_code:"demo",email:"buyer@example.com",password:.}'
}
# 首次注册时执行。已注册的用户直接登录。
credentials | curl -fsS "$API/auth/register" -H 'Content-Type: application/json' --data-binary @-
TOKEN=$(credentials | curl -fsS "$API/auth/login" -H 'Content-Type: application/json' --data-binary @- | jq -er .access_token)
unset PASSWORD
```

注册和登录也支持 `/v1/auth/register`、`/v1/auth/login`。注册只创建普通客户，邮箱在同一租户内唯一。注册成功返回 201，邮箱已占用或租户不可用返回 409。登录失败统一返回 401。两个接口共用单实例限流，每个来源 IP 每分钟最多 30 次，超过时返回 429 和 `Retry-After`。

登录返回 `access_token`、`token_type` 和 Unix 秒格式的 `expires_at`。令牌默认有效 1 小时，可通过 `RT_AUTH_TOKEN_TTL` 调整。部署时通过 `RT_AUTH_JWT_SECRET` 注入至少 32 字节的密钥。业务接口只从已验签的 JWT 读取租户和用户身份。

## 下单与支付

在同一终端中使用登录得到的 `TOKEN`。

```bash
# 下单（Idempotency-Key 必填；同键同请求重放返回 200 + Idempotent-Replayed: true，同键不同请求返回 422）
curl -s localhost:8080/api/v1/orders -H "Authorization: Bearer $TOKEN" \
  -H 'Idempotency-Key: demo-order-0001' -d '{"items":[{"sku":"SKU-003","quantity":2}]}'

curl -s localhost:8080/api/v1/orders/<order_no> -H "Authorization: Bearer $TOKEN"              # 查询
curl -s -X POST localhost:8080/api/v1/orders/<order_no>/payments -H "Authorization: Bearer $TOKEN"  # 发起支付
curl -s -X POST localhost:8080/api/v1/orders/<order_no>/cancel -H "Authorization: Bearer $TOKEN"    # 取消
curl -s localhost:8080/api/v1/inventories/SKU-003 -H "Authorization: Bearer $TOKEN"            # 库存

# 模拟渠道回调（HMAC 签名），-repeat 演示重复投递：只有第一次 APPLIED，其余 DUPLICATE
go run ./cmd/devtool mockpay -payment <payment_no> -amount 3980 -repeat 3
```

| 接口 | 说明 |
|---|---|
| `POST /api/v1/orders` | 同事务：插入订单与明细、条件更新预扣库存、写预占与状态日志；任一 SKU 不足整单回滚（409 `INSUFFICIENT_STOCK`） |
| `POST /api/v1/orders/{no}/cancel` | `PENDING_PAYMENT → CANCELLED`，同事务释放库存、关闭待支付的支付单；重复取消幂等 |
| `POST /api/v1/orders/{no}/payments` | 锁订单后发起支付；已有 `PENDING` 支付单则返回它；过了支付截止时间返回 409 `ORDER_EXPIRED` |
| `POST /api/v1/payments/callbacks/mock` | 渠道回调，无 JWT，校验 `X-Mock-Signature`。取消或超时关单后收到成功回调会自动创建退款单 |

## 超时关单

下单时由 server 按 `RT_ORDER_PAY_TIMEOUT`（默认 `15m`）写入支付截止时间。worker 启动后立即扫描到期的待支付订单，每批最多 `RT_ORDER_EXPIRY_BATCH_SIZE`（默认 100）单，扫完一轮后等待 `RT_ORDER_EXPIRY_SCAN_INTERVAL`（默认 `10s`）。修改支付时限只影响新订单。

每笔关单在同一事务里将订单和待支付单转为 `CLOSED`、释放库存并记录 `TIMEOUT`。如果支付成功回调先完成，订单保持 `PAID`。如果关单先完成，迟到的成功回调会创建一张全额退款单，worker 自动执行模拟退款。

本地联调可在启动 server 前设 `RT_ORDER_PAY_TIMEOUT=30s`，启动 worker 前设 `RT_ORDER_EXPIRY_SCAN_INTERVAL=1s`。下单并发起支付，暂不发送回调。到期后查询订单和库存，确认状态为 `CLOSED` 且预占已释放。

## 模拟全额退款

升级已有环境时先执行 `go run ./cmd/migrate up`，再启动新版 server 和 worker。迁移 000008 会让历史待退款单进入扫描范围。以下示例使用上面已成功支付的 3980 分订单。

```bash
# 将 <order_no> 替换为订单号。只允许空请求体，金额取自原支付单。
curl -s -X POST localhost:8080/api/v1/orders/<order_no>/refunds \
  -H "Authorization: Bearer $TOKEN" -H 'Idempotency-Key: demo-refund-0001'
```

首次申请返回 201 和 `refund_no`。同一租户、同一订单用原键重放会返回 200 和当前退款状态。换订单复用键返回 422。其他用户或租户访问返回 404。用户退款成功后，订单和支付单变为 `REFUNDED`，库存回补一次。迟到支付退款只更新支付单和退款单。

worker 每 2 秒最多扫描 100 单，进程内模拟渠道默认返回签名成功通知。用 `RT_PAYMENT_MOCK_REFUND_RESULT=FAILED` 启动 worker 可演练失败。首次和第二次失败分别等待 5 秒、10 秒，第三次失败后停止重试。用户订单恢复 `PAID`，可用新键重新申请。迟到支付退款耗尽重试后，对账会报 `REFUND_FAILED`。

手工测试时，在申请前暂停 worker，再用返回的退款号调用 `POST /api/v1/refunds/callbacks/mock`。以下命令发送同一份签名通知三次，预期一次 `APPLIED`、两次 `DUPLICATE`。只在模拟环境使用。

```bash
go run ./cmd/devtool mockrefund -refund <refund_no> -amount 3980 -attempt 1 -repeat 3
```

## 对账

```bash
make reconcile                                     # 全部租户、最近 24 小时，结果写入 reconciliation_runs / _issues
go run ./cmd/reconcile -tenant 1 -since 2h -dry-run  # 只看报告不写库
go run ./cmd/reconcile -from 2026-12-10T00:00:00+08:00 -to 2026-12-11T00:00:00+08:00 -format json
```

退出码 0 = 无 ERROR；2 = 有 ERROR 级问题（`-strict` 时 WARN 也算）；1 = 运行失败。检查项与处理建议见 [对账说明](docs/architecture/reconciliation.md)。

> 版本进度见 [V0.2 里程碑](https://github.com/EthanChenLabs/reliable-trade/milestone/1)。

## GHCR 镜像与版本核对

[CI](.github/workflows/ci.yml) 在测试通过后构建 `linux/amd64` 镜像，记录解压后大小，并用 Trivy 报告 HIGH / CRITICAL 漏洞。扫描执行失败会阻止发布，发现漏洞仅报告。只有发布任务获得 `packages: write`，使用仓库的 `GITHUB_TOKEN` 推送已扫描的镜像。

| 触发条件 | `ghcr.io/ethanchenlabs/reliable-trade` 标签及运行版本 |
|---|---|
| PR | 构建并扫描，不推送 |
| 推送到 `main` | 完整的 Git 提交 SHA |
| 推送正式版本标签 `v0.2.x` | 原样保留标签，如 `v0.2.1`，不覆盖同一提交的 SHA 镜像 |

部署或回滚时，从发布任务的 Summary 复制带摘要的镜像地址 `ghcr.io/ethanchenlabs/reliable-trade@sha256:…`，确保拉取同一份镜像。默认入口为 `/app/server`，可指定 `/app/worker`、`/app/migrate` 或 `/app/reconcile`。私有包需要先用有读取权限的账号登录 GHCR。

```bash
# 在已发布的 main 提交上执行，也可将 version 换成已发布的 v0.2.x 标签
version=$(git rev-parse HEAD)
image=ghcr.io/ethanchenlabs/reliable-trade:$version
docker pull "$image"
docker image inspect --format '{{json .Config.Labels}}' "$image"
curl -fsS localhost:8080/healthz  # 部署后核对 version，worker 查看日志中的 version
```

复现构建时，在同一提交上使用相同的 `VERSION` 和 CI 的 BuildKit 摘要，按工作流中的构建命令执行。Dockerfile 固定编译器、运行时和构建前端的摘要，Go 依赖由 `go.mod` 和 `go.sum` 锁定。CI 通过 `SOURCE_DATE_EPOCH=0` 和 `rewrite-timestamp=true` 统一时间戳，关闭随构建变化的 provenance。更新基础镜像时应同时更新对应摘要并重新扫描。

## 文档

- [单节点 K3s 部署与验证](deploy/k8s/README.md)
- [Runbook：升级与回滚](docs/runbooks/rollback.md)
- [项目规划](docs/reliable-trade-plan.md)
- [开发计划](docs/development-plan.md)
- [核心状态机](docs/architecture/state-machines.md)
- [数据模型与 ER 图](docs/architecture/data-model.md)
- [对账说明](docs/architecture/reconciliation.md)
- [持续下单负载与发布期间对账](tests/load/README.md)
- [持续交易下的 K3s 滚动升级与回滚演练报告](docs/reports/2026-12-13-sustained-trade-release.md)
- [架构决策记录](docs/adr/README.md)
- [贡献指南](CONTRIBUTING.md)
- [更新日志](CHANGELOG.md)

## 许可证

本项目采用 [MIT 许可证](LICENSE)。
