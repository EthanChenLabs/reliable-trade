# reliable-trade

High-reliability transaction system built with Go and Kubernetes.

> 基于 Go 与 Kubernetes 的高可靠交易系统实验项目（项目简介待补充）

## 目录结构

```
reliable-trade/
├── cmd/
│   ├── server/        # HTTP API 入口（Gin）
│   ├── worker/        # 后台任务入口（超时关闭、对账、MQ 消费）
│   └── migrate/       # 数据库迁移（迁移文件内嵌在二进制中）
├── internal/
│   ├── app/           # 依赖装配、模块接口
│   ├── user/ order/ payment/ inventory/   # 业务模块
│   └── platform/      # config、logger、database、cache、mq、httpserver、health、tenant、migrator
├── migrations/        # golang-migrate SQL 迁移（MySQL 8.4，tenant_id 共享表）
├── configs/           # 示例配置
├── deploy/compose/    # 本地 Docker Compose
└── docs/              # 规划、架构（状态机、ER 图）、ADR
```

## 快速开始

需要 Docker（含 Compose v2）；本机开发另需 Go 1.26+。

```bash
# 一键启动 MySQL、Redis、RabbitMQ，执行迁移，再启动 server 与 worker
make up                       # 等价于 docker compose -f deploy/compose/docker-compose.yml up -d --build

curl localhost:8080/healthz   # 存活：{"status":"ok"}
curl localhost:8080/readyz    # 就绪：{"status":"ok","checks":{"mysql":"ok","rabbitmq":"ok","redis":"ok"}}

make logs                     # 查看日志
make down                     # 停止（make down ARGS=-v 同时清空数据卷）
```

本机运行 Go 进程、中间件仍用 Compose：

```bash
make up && docker compose -f deploy/compose/docker-compose.yml stop server worker
make run-server               # 默认配置即连接 127.0.0.1 上的 MySQL / Redis / RabbitMQ
make test                     # 单元测试
```

配置优先级：默认值 → 配置文件（`-config` 或 `RT_CONFIG`，示例见 [configs/config.example.yaml](configs/config.example.yaml)）→ 环境变量（`RT_MYSQL_DSN`、`RT_LOG_LEVEL` 等）。Compose 中的账号密码仅用于本地开发，可在 `deploy/compose/.env` 覆盖。

迁移命令：`go run ./cmd/migrate up | down N | version | force V`。

> 当前处于 V0.1a：骨架、配置、日志、迁移与 Compose 已就绪，业务接口尚未实现（见[项目规划 §09](docs/reliable-trade-plan.md)）。

## 文档

- [项目规划](docs/reliable-trade-plan.md)
- [开发计划](docs/development-plan.md)
- [核心状态机](docs/architecture/state-machines.md)
- [数据模型与 ER 图](docs/architecture/data-model.md)
- [架构决策记录](docs/adr/README.md)
- [贡献指南](CONTRIBUTING.md)
- [更新日志](CHANGELOG.md)

## 许可证

本项目采用 [MIT 许可证](LICENSE)。
