package tenant

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type order struct {
	ID       uint64
	TenantID uint64
	OrderNo  string
}

func dryRunDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(mysql.New(mysql.Config{
		DSN:                       "u:p@tcp(127.0.0.1:1)/x",
		SkipInitializeWithVersion: true,
	}), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestContextRoundTrip(t *testing.T) {
	ctx := WithID(context.Background(), 42)
	id, err := MustID(ctx)
	if err != nil || id != 42 {
		t.Fatalf("got %d, %v", id, err)
	}
	if _, err := MustID(context.Background()); !errors.Is(err, ErrMissing) {
		t.Fatalf("expected ErrMissing, got %v", err)
	}
	if _, ok := FromContext(WithID(context.Background(), 0)); ok {
		t.Fatal("zero tenant id must be treated as missing")
	}
}

func TestScopeAddsTenantCondition(t *testing.T) {
	ctx := WithID(context.Background(), 7)
	var out []order
	stmt := dryRunDB(t).WithContext(ctx).Scopes(Scope(ctx)).Where("order_no = ?", "A1").Find(&out).Statement

	sql := stmt.SQL.String()
	if !strings.Contains(sql, "`orders`.tenant_id = ?") {
		t.Fatalf("tenant condition missing: %s", sql)
	}
	found := false
	for _, v := range stmt.Vars {
		if v == uint64(7) {
			found = true
		}
	}
	if !found {
		t.Fatalf("unexpected vars: %v", stmt.Vars)
	}
}

func TestScopeWithoutTenantFails(t *testing.T) {
	var out []order
	err := dryRunDB(t).Scopes(Scope(context.Background())).Find(&out).Error
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("expected ErrMissing, got %v", err)
	}
}
