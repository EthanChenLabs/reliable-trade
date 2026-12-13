# reliable-trade

一个用 Go 和 Kubernetes 演练交易可靠性的 V0.x 实验项目。它用模拟电商订单贯穿下单、预占库存、支付、取消、超时关单和退款，再用对账核对订单、支付、库存与状态日志。部署演练覆盖健康探针、优雅退出、持续交易下的滚动升级和回滚。

适合在本地学习事务边界、幂等、租户隔离和发布验证。所有交易均使用虚构数据与模拟支付渠道。当前范围和验证条件见[已知限制](#已知限制)。

## 架构

server 和 worker 从同一镜像启动，分别处理 HTTP 请求和后台任务。业务代码按用户、订单、支付、库存分模块，核心写入以 MySQL 事务为边界。交易接口从 JWT 取得租户身份，数据库使用共享表和 `tenant_id` 隔离。Redis 和 RabbitMQ 已接入连接管理与就绪检查。

```mermaid
flowchart LR
    subgraph lab["Docker Compose 或单节点 K3s"]
        entry["Compose HTTP 端口 / K8s Service"] --> server["server · HTTP API"]
        server --- modules["用户 · 订单 · 支付 · 库存"]
        modules --> mysql[("MySQL · 交易数据")]
        worker["worker · 超时关单 / 模拟退款"] --> mysql
        server --> redis[("Redis")]
        server --> mq["RabbitMQ"]
        worker --> redis
        worker --> mq
        migrate["migrate · 发布前迁移"] --> mysql
        reconcile["reconcile · 交易一致性检查"] --> mysql
    end
    client["客户端 / 模拟支付回调"] --> entry
```

### 从代码到部署

```mermaid
flowchart LR
    src["main 提交 / 版本标签"] --> ci["GitHub Actions · 测试、构建、扫描"]
    ci --> registry["GHCR · SHA 或 SemVer 标签"]
    registry --> migrate["K3s · 迁移 Job"]
    migrate --> rollout["滚动更新 server 和 worker"]
    rollout --> audit["发布后对账 Job"]
    rollout --> rollback["手动回滚镜像与配置"]
    rollback --> audit
```

PR 会构建和扫描镜像。推送到 `main` 时按完整 Git SHA 发布，`v0.2.x` 标签按原版本号发布。可用发布任务 Summary 中的镜像摘要固定部署版本，用 `/healthz` 或 worker 启动日志核对版本。发布后对账会核验已提交交易，回滚时数据库迁移保留。见 [CI 工作流](.github/workflows/ci.yml)、[升级与回滚手册](docs/runbooks/rollback.md)和 [K3s 演练实测](docs/reports/2026-12-13-sustained-trade-release.md)。

## 快速开始

想直接体验两个租户的订单、模拟支付和对账，可运行 `bash scripts/demo.sh compose`。K3s 已部署含演示入口的镜像后，也可运行 `bash scripts/demo.sh k8s`。配置、验收字段及排查入口见[一键模拟交易](docs/runbooks/demo.md)。

### 用 Docker Compose 启动

需要 Docker（含 Compose v2）。在仓库根目录运行，全套服务会等待 MySQL 就绪并自动执行迁移。

```bash
docker compose -f deploy/compose/docker-compose.yml up -d --build
docker compose -f deploy/compose/docker-compose.yml ps -a
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/readyz
```

预期 `migrate` 退出码为 0，server 和 worker 仍在运行。`/healthz` 返回状态和构建版本，`/readyz` 的 MySQL、Redis、RabbitMQ 三项均为 `ok`。Windows PowerShell 可用 `curl.exe`。本地账号和默认配置仅用于实验，端口冲突时可参考 [Compose 环境变量示例](deploy/compose/.env.example)。

### 跑一笔交易并对账

下面的 Bash 命令使用刚启动的 Compose 实验环境和默认模拟支付密钥，需要 Go 1.26+、curl 和 jq。Windows 可在 Git Bash 或 WSL 中执行。示例默认使用 MySQL 3306 和 HTTP 8080，更改过端口或账号时请先设置 `RT_MYSQL_DSN` 和 `API`。

```bash
export RT_MYSQL_DSN="${RT_MYSQL_DSN:-rt:rt@tcp(127.0.0.1:3306)/reliable_trade?parseTime=true&loc=UTC}"
API="${API:-http://127.0.0.1:8080/api/v1}"
go run ./cmd/devtool seed

demo_id="$(date +%s)-$RANDOM"
read -rsp '输入实验账号密码（8–72 字节） ' demo_password
printf '\n'
credentials() {
  printf '%s' "$demo_password" | jq -Rs --arg email "buyer-$demo_id@example.test" \
    '{tenant_code:"demo",email:$email,password:.}'
}

credentials | curl -fsS "$API/auth/register" -H 'Content-Type: application/json' --data-binary @- -w '\n'
token=$(credentials | curl -fsS "$API/auth/login" -H 'Content-Type: application/json' --data-binary @- | jq -er '.access_token')
unset demo_password

created=$(curl -fsS "$API/orders" \
  -H "Authorization: Bearer $token" -H "Idempotency-Key: quickstart-$demo_id" \
  -H 'Content-Type: application/json' --data-binary '{"items":[{"sku":"SKU-003","quantity":2}]}')
order_no=$(jq -er '.order_no' <<< "$created")

payment=$(curl -fsS -X POST "$API/orders/$order_no/payments" -H "Authorization: Bearer $token")
payment_no=$(jq -er '.payment_no' <<< "$payment")
amount=$(jq -er '.amount' <<< "$payment")
currency=$(jq -er '.currency' <<< "$payment")

go run ./cmd/devtool mockpay -url "$API/payments/callbacks/mock" \
  -payment "$payment_no" -amount "$amount" -currency "$currency" -repeat 2

curl -fsS "$API/orders/$order_no" -H "Authorization: Bearer $token" | jq -e '.status == "PAID"'
unset token
go run ./cmd/reconcile -since 1h -dry-run
```

两次回调预期依次返回 `APPLIED` 和 `DUPLICATE`，订单状态为 `PAID`。在全新的实验库中，对账应检查到 1 笔订单，输出 `ERROR 0`、`WARN 0`。`-dry-run` 只输出结果。需要查日志、尝试取消或模拟退款时，可参考[本地开发与交易联调](docs/runbooks/local-development.md)。

### 部署到单节点 K3s

需要 Linux amd64 节点、Kubernetes 1.35+、默认 StorageClass 和集群 DNS。确认 kubectl 指向实验集群。首次部署可选 GHCR 已发布镜像或本地构建后导入的镜像。使用私有 GHCR 包时，先配置命名空间的 `ghcr` 拉取凭据。详见 [K3s 部署说明](deploy/k8s/README.md)。

```bash
# 完成 GHCR 拉取凭据配置后，使用已发布的版本首次安装
IMAGE=ghcr.io/ethanchenlabs/reliable-trade:v0.2.0 bash deploy/k8s/deploy.sh
kubectl -n reliable-trade get deploy,sts,pod,job,pvc
kubectl -n reliable-trade port-forward service/server 18080:8080
```

另开终端访问 `http://127.0.0.1:18080/healthz` 和 `/readyz`。首次安装完成后，用发布脚本升级或回滚。具体前置条件和对账步骤见[升级与回滚手册](docs/runbooks/rollback.md)。

## 已知限制

- 单节点 K3s、单副本 MySQL、Redis 和 RabbitMQ 都存在单点故障。已提交的演练报告覆盖本地故障和发布场景，生产容量与可用性尚未验证。
- 支付和退款使用模拟渠道，退款仅支持全额。示例配置、演示密钥和数据只用于实验环境。
- 多租户使用同库共享表。JWT、租户条件和集成测试用于校验访问隔离，当前部署共用数据库和中间件。
- 发布策略为滚动更新、手动回滚，以及网关按权重手动分流的 stable / canary 灰度（`scripts/canary.sh`，见 [deploy/k8s](deploy/k8s/README.md#网关与-canary)）。按租户固定分流、指标驱动的自动中止和更多可观测性见[路线图](docs/reliable-trade-plan.md)。

## 文档与贡献

- 业务与设计：[状态机](docs/architecture/state-machines.md)、[数据模型与 ER 图](docs/architecture/data-model.md)、[对账规则](docs/architecture/reconciliation.md)、[架构决策](docs/adr/README.md)
- 实验操作：[本地开发与交易联调](docs/runbooks/local-development.md)、[K3s 部署](deploy/k8s/README.md)、[持续下单负载客户端](tests/load/README.md)
- 项目进度：[V0.2 里程碑](https://github.com/EthanChenLabs/reliable-trade/milestone/1)、[路线图](docs/reliable-trade-plan.md)、[更新日志](CHANGELOG.md)
- 参与方式：[贡献指南](CONTRIBUTING.md)。从最新 `main` 创建分支，完成测试后通过 PR 提交。

本项目采用 [MIT 许可证](LICENSE)。
