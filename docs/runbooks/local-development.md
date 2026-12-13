# 本地开发与交易联调

首次启动、注册、下单和支付见[快速开始](../../README.md#快速开始)。本页说明如何查看进程与配置，以及如何继续演练超时关单、取消和全额退款。

## 运行和配置

从仓库根目录查看日志或停止 Compose 项目。停止后保留数据卷。

```bash
docker compose -f deploy/compose/docker-compose.yml logs -f server worker
docker compose -f deploy/compose/docker-compose.yml down
```

本机运行 Go 进程、中间件仍用 Compose。以下命令使用默认端口，自定义端口需在应用配置和测试连接字符串中同步调整。

```bash
docker compose -f deploy/compose/docker-compose.yml up -d --wait mysql redis rabbitmq
go run ./cmd/migrate up
make run-server
# 另开终端
make run-worker

# 测试可在另一终端执行
make test
make test-integration
```

应用依次加载默认值、配置文件、环境变量，后者覆盖前者。用 `-config` 或 `RT_CONFIG` 指定 YAML，连接和日志可用 `RT_MYSQL_DSN`、`RT_LOG_LEVEL` 等环境变量调整。Compose 的数据库和端口配置见[环境变量示例](../../deploy/compose/.env.example)。完整字段见[应用配置模板](../../configs/config.example.yaml)。

```bash
go run ./cmd/migrate up
go run ./cmd/migrate version
```

`down N` 和 `force V` 供本地迁移演练或排障使用。发布回滚的数据库处理方式见[升级与回滚手册](rollback.md)。

## 注册和登录

注册和登录也支持 `/v1/auth/register`、`/v1/auth/login`。注册只创建普通客户，邮箱在同一租户内唯一。注册成功返回 201，邮箱已占用或租户不可用返回 409。登录失败统一返回 401。两个接口共用单实例限流，每个来源 IP 每分钟最多 30 次，超过时返回 429 和 `Retry-After`。

登录返回 `access_token`、`token_type` 和 Unix 秒格式的 `expires_at`。令牌默认有效 1 小时，可通过 `RT_AUTH_TOKEN_TTL` 调整。部署时通过 `RT_AUTH_JWT_SECRET` 注入至少 32 字节的密钥。业务接口只从已验签的 JWT 读取租户和用户身份。

## 下单、支付和取消

| 接口 | 说明 |
|---|---|
| `POST /api/v1/orders` | 同事务：插入订单与明细、条件更新预扣库存、写预占与状态日志；任一 SKU 不足整单回滚（409 `INSUFFICIENT_STOCK`） |
| `POST /api/v1/orders/{no}/cancel` | `PENDING_PAYMENT → CANCELLED`，同事务释放库存、关闭待支付的支付单；重复取消幂等 |
| `POST /api/v1/orders/{no}/payments` | 锁订单后发起支付；已有 `PENDING` 支付单则返回它；过了支付截止时间返回 409 `ORDER_EXPIRED` |
| `POST /api/v1/payments/callbacks/mock` | 渠道回调，无 JWT，校验 `X-Mock-Signature`。取消或超时关单后收到成功回调会自动创建退款单 |

同一租户内用相同幂等键和请求体重放下单，返回 200 和 `Idempotent-Replayed: true`。相同键配不同请求体返回 422。可用 `GET /api/v1/orders/{no}` 查询订单，用 `GET /api/v1/inventories/{sku}` 查看库存。

## 超时关单

下单时由 server 按 `RT_ORDER_PAY_TIMEOUT`（默认 `15m`）写入支付截止时间。worker 启动后立即扫描到期的待支付订单，每批最多 `RT_ORDER_EXPIRY_BATCH_SIZE`（默认 100）单，扫完一轮后等待 `RT_ORDER_EXPIRY_SCAN_INTERVAL`（默认 `10s`）。修改支付时限只影响新订单。

每笔关单在同一事务里将订单和待支付单转为 `CLOSED`、释放库存并记录 `TIMEOUT`。如果支付成功回调先完成，订单保持 `PAID`。如果关单先完成，迟到的成功回调会创建一张全额退款单，worker 自动执行模拟退款。

本地联调可在启动 server 前设 `RT_ORDER_PAY_TIMEOUT=30s`，启动 worker 前设 `RT_ORDER_EXPIRY_SCAN_INTERVAL=1s`。下单并发起支付，暂不发送回调。到期后查询订单和库存，确认状态为 `CLOSED` 且预占已释放。

## 模拟全额退款

升级已有环境时先执行 `go run ./cmd/migrate up`，再启动新版 server 和 worker。迁移 000008 会让历史待退款单进入扫描范围。以下示例使用快速开始中已成功支付的 3,980 分订单。用该订单所属用户重新登录，把访问令牌设为 `token`，并保留 `API` 与 `order_no`。

```bash
# 只允许空请求体，金额取自原支付单。
curl -fsS -X POST "$API/orders/$order_no/refunds" \
  -H "Authorization: Bearer $token" -H 'Idempotency-Key: demo-refund-0001'
```

首次申请返回 201 和 `refund_no`。同一租户、同一订单用原键重放会返回 200 和当前退款状态。换订单复用键返回 422。其他用户或租户访问返回 404。用户退款成功后，订单和支付单变为 `REFUNDED`，库存回补一次。迟到支付退款只更新支付单和退款单。

worker 每 2 秒最多扫描 100 单，进程内模拟渠道默认返回签名成功通知。用 `RT_PAYMENT_MOCK_REFUND_RESULT=FAILED` 启动 worker 可演练失败。首次和第二次失败分别等待 5 秒、10 秒，第三次失败后停止重试。用户订单恢复 `PAID`，可用新键重新申请。迟到支付退款耗尽重试后，对账会报 `REFUND_FAILED`。

手工测试时，在申请前暂停 worker，再用返回的退款号调用 `POST /api/v1/refunds/callbacks/mock`。以下命令发送同一份签名通知三次，预期一次 `APPLIED`、两次 `DUPLICATE`。只在模拟环境使用。

```bash
go run ./cmd/devtool mockrefund -url "$API/refunds/callbacks/mock" \
  -refund "$refund_no" -amount 3980 -attempt 1 -repeat 3
```

## 对账

```bash
make reconcile                                     # 全部租户、最近 24 小时，结果写入 reconciliation_runs / _issues
go run ./cmd/reconcile -tenant 1 -since 2h -dry-run  # 只看报告不写库
go run ./cmd/reconcile -from 2026-12-10T00:00:00+08:00 -to 2026-12-11T00:00:00+08:00 -format json
```

退出码 0 = 无 ERROR。退出码 2 表示有 ERROR 级问题（`-strict` 时 WARN 也算），退出码 1 表示运行失败。检查项与处理建议见 [对账说明](../architecture/reconciliation.md)。

## 镜像复现

构建输入保持一致时，可在同一提交上使用相同的 `VERSION` 和 CI 的 BuildKit 摘要重建镜像。Dockerfile 固定编译器、运行时和构建前端的摘要，Go 依赖由 `go.mod` 与 `go.sum` 锁定。CI 统一时间戳并关闭构建 provenance，使镜像摘要可复现。更新基础镜像时同时更新摘要并重新扫描。具体构建参数见 [CI 工作流](../../.github/workflows/ci.yml)。
