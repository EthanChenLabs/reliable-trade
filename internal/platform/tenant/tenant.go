// Package tenant 在 context 中传递租户 ID，并为 GORM 提供强制的租户过滤条件。
//
// 规则见 docs/adr/0001-shared-table-multi-tenancy.md：
//   - tenant_id 只能由鉴权中间件从 JWT 写入 context（WithID），业务代码不得从请求参数构造；
//   - 仓储层通过 Scope / MustID 读取租户，取不到时返回 ErrMissing，不做无租户条件的查询；
//   - 跨租户扫描只允许出现在以 SystemScan 开头命名的系统仓储方法中。
package tenant

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// ID 是租户主键（tenants.id）。
type ID uint64

type ctxKey struct{}

// ErrMissing 表示 context 中没有租户信息。
var ErrMissing = errors.New("tenant: missing tenant id in context")

// WithID 返回带租户 ID 的 context。id 为 0 视为无效，不写入。
func WithID(ctx context.Context, id ID) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext 读取租户 ID。
func FromContext(ctx context.Context) (ID, bool) {
	id, ok := ctx.Value(ctxKey{}).(ID)
	return id, ok && id != 0
}

// MustID 读取租户 ID，缺失时返回 ErrMissing。
func MustID(ctx context.Context) (ID, error) {
	id, ok := FromContext(ctx)
	if !ok {
		return 0, ErrMissing
	}
	return id, nil
}

// Scope 返回一个 GORM scope，为查询追加 `<table>.tenant_id = ?`。
// context 中没有租户时，scope 会给语句添加 ErrMissing，使查询失败而不是扫全表。
//
//	db.WithContext(ctx).Scopes(tenant.Scope(ctx)).Find(&orders)
func Scope(ctx context.Context) func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		id, ok := FromContext(ctx)
		if !ok {
			_ = db.AddError(ErrMissing)
			return db
		}
		table := db.Statement.Table
		if table == "" {
			model := db.Statement.Model
			if model == nil {
				model = db.Statement.Dest
			}
			if model != nil {
				if err := db.Statement.Parse(model); err == nil {
					table = db.Statement.Schema.Table
				}
			}
		}
		col := "tenant_id"
		if table != "" {
			col = db.Statement.Quote(table) + ".tenant_id"
		}
		return db.Where(col+" = ?", uint64(id))
	}
}
