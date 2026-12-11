# 更新日志

本文件记录项目的所有重要变更，格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。

## [Unreleased]

### 新增

- 初始化项目目录结构
- 核心状态机、数据模型（ER 图）与 ADR 0001（共享表多租户）
- Gin 模块化单体骨架：`cmd/server`、`cmd/worker`、`cmd/migrate`，user / order / payment / inventory 模块占位
- 配置加载（默认值 → YAML → `RT_*` 环境变量）、slog 结构化日志、请求 ID、访问日志、panic 恢复
- `/healthz` 与 `/readyz`（检查 MySQL、Redis、RabbitMQ），SIGTERM 优雅退出与摘流等待
- 租户上下文与 GORM 强制租户条件（`tenant.Scope`）
- golang-migrate 数据库迁移（12 张表，对应数据模型文档）
- Docker Compose 一键启动（MySQL 8.4、Redis 7.4、RabbitMQ 4.1）、Dockerfile、Makefile、CI（gofmt / vet / test）
- ADR 0002：第一阶段采用模块化单体 + MySQL + RabbitMQ
