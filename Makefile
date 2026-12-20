COMPOSE := docker compose -f deploy/compose/docker-compose.yml
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: help build test test-integration vet fmt up down logs ps migrate-up migrate-down run-server run-worker reconcile

help: ## 列出可用命令
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-14s %s\n", $$1, $$2}'

build: ## 编译 server / worker / migrate / reconcile 到 bin/
	@for c in server worker migrate reconcile; do go build -ldflags "$(LDFLAGS)" -o bin/$$c ./cmd/$$c || exit 1; done

test: ## 运行单元测试（设置 RT_TEST_MYSQL_DSN 时同时运行集成测试）
	go test -race ./...

TEST_DSN ?= rt:rt@tcp(127.0.0.1:3306)/reliable_trade?parseTime=true&loc=UTC
TEST_REDIS ?= 127.0.0.1:6379
TEST_AMQP ?= amqp://rt:rt@127.0.0.1:5672/
test-integration: ## 对 Compose 中的 MySQL / Redis / RabbitMQ 运行集成与故障注入测试（需先 make up）
	RT_TEST_MYSQL_DSN='$(TEST_DSN)' RT_TEST_REDIS_ADDR='$(TEST_REDIS)' RT_TEST_RABBITMQ_URL='$(TEST_AMQP)' go test -race -count=1 ./tests/integration/... ./tests/chaos/... ./internal/platform/mq/... ./internal/platform/cache/... ./internal/platform/outbox/...

vet: ## 静态检查
	go vet ./...

fmt: ## 格式化
	gofmt -w cmd internal migrations tests

up: ## Compose 一键启动全部服务（含迁移）
	VERSION=$(VERSION) $(COMPOSE) up -d --build

down: ## 停止服务（保留数据卷；加 -v 清空数据：make down ARGS=-v）
	$(COMPOSE) down $(ARGS)

logs: ## 查看 server / worker 日志
	$(COMPOSE) logs -f server worker

ps: ## 查看服务状态
	$(COMPOSE) ps

migrate-up: ## 在本机对 Compose 中的 MySQL 执行迁移
	go run ./cmd/migrate up

migrate-down: ## 回退 1 步迁移
	go run ./cmd/migrate down 1

run-server: ## 本机运行 server（依赖 make up 启动的中间件）
	RT_LOG_FORMAT=text go run ./cmd/server

run-worker: ## 本机运行 worker
	RT_LOG_FORMAT=text go run ./cmd/worker

reconcile: ## 对账（只读）：make reconcile ARGS='-since 24h -tenant 1 -dry-run'
	go run ./cmd/reconcile $(ARGS)
