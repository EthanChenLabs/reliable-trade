// Package migrations 内嵌数据库迁移文件（golang-migrate 格式：NNNNNN_name.up.sql / .down.sql）。
//
// 约定：
//   - 已合并到 main 的迁移文件不再修改，变更一律新增迁移；
//   - 表结构变更遵循 Expand/Contract（先加后删，兼容新旧两个版本），见计划 §05；
//   - 不建数据库外键约束（见 docs/architecture/data-model.md 第 1 节）。
package migrations

import "embed"

// FS 包含本目录下全部 .sql 迁移文件。
//
//go:embed *.sql
var FS embed.FS
