# 一键模拟交易

演示使用两个虚构租户 `demo-north` 和 `demo-south`。首次为每个租户初始化两个 SKU，各有 100 件可售库存。每次运行都会通过 HTTP 注册和登录一个新的实验账号，然后交替支付和取消订单。默认每个租户生成 6 笔订单，3 笔支付、3 笔取消。

程序会查询订单终态，按租户在 MySQL 逐笔核对，并用现有对账模块分别运行对账。仅用于 `local`、`test` 或 `dev` 实验配置。全部数据为虚构数据，模拟支付使用实验环境的签名密钥。

## Docker Compose

在仓库根目录执行，需要 Docker Compose v2 和 Bash。Windows 可使用 Git Bash。脚本会从源码构建镜像，启动独立的 `reliable-trade-demo` 项目并等待迁移，然后运行演示。

```bash
bash scripts/demo.sh compose
```

默认 HTTP 端口为 `127.0.0.1:18085`，其他端口也绑定本机。端口占用时，可先用环境变量覆盖。样例见 [Compose 示例配置](../../configs/demo.compose.env.example)。

```bash
HTTP_PORT=127.0.0.1:18086 DEMO_ORDERS=4 bash scripts/demo.sh compose
```

用 `DEMO_ORDERS=0` 只初始化种子数据并注册账号。若要手工登录，在启动前将择定的实验密码设置为环境变量 `RT_DEMO_PASSWORD`（8–72 字节），然后用输出的 `tenant` 和 `email` 调用登录 API。默认每次生成随机密码，输出只显示账号邮箱。

停止默认实验项目并保留数据卷。

```bash
docker compose -p reliable-trade-demo --env-file configs/demo.compose.env.example \
  -f deploy/compose/docker-compose.yml down
```

## 单节点 K3s

先按 [K3s 部署说明](../../deploy/k8s/README.md) 安装包含 `/app/demo` 的镜像。以下是一个本地构建示例。在 Docker 和 K3s 位于同一台 Linux 机器上时，可导入到默认 K3s containerd 镜像空间。部署和演示使用同一实验命名空间。

```bash
version=demo-$(git rev-parse --short HEAD)
image="reliable-trade:$version"
docker build --platform linux/amd64 --provenance=false --build-arg VERSION="$version" -t "$image" .
docker save "$image" | sudo k3s ctr images import -
NAMESPACE=reliable-trade-demo IMAGE="$image" bash deploy/k8s/deploy.sh
```

之后，在该命名空间一键生成并核对交易。

```bash
NAMESPACE=reliable-trade-demo bash scripts/demo.sh k8s
```

可以用 `KUBE_CONTEXT` 指定实验集群。脚本读取 server Deployment 的镜像并创建一次性 Job。Job 通过现有 ConfigMap 和 Secret 获取环境配置、数据库连接及模拟支付签名密钥。每租户的默认订单数和资源配置见 [K3s Job 示例](../../configs/demo.k8s.yaml)。使用 GHCR 私有包时，Job 沿用部署的镜像拉取凭据。确认选用包含演示入口的已发布标签或 SHA。

## 如何看结果

程序为每个租户输出一条 JSON 记录。默认验收条件如下。

| 字段 | 预期 |
|---|---|
| `tenant` | 分别为 `demo-north` 和 `demo-south` |
| `paid`、`cancelled` | 每个租户各 3 笔 |
| `orders_checked` | 每个租户至少 6 笔，短时间内重复运行可能包含前一批 |
| `errors` | 两个租户均为 0，即对账 `ERROR 0` |
| `reconcile_run_id` | 本租户在 `reconciliation_runs` 中的对账记录 |

每次运行有独立的交易标识与实验账号。重复初始化沿用已有的租户、商品和库存，已支付订单继续扣减可售数量。若想从初始库存开始演练，使用新的 Compose 项目或命名空间。发生接口、数据库或对账错误时命令以非零状态退出。可用 Job 日志和对账记录追踪失败的步骤。
