package migrator

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/EthanChenLabs/reliable-trade/migrations"
)

func TestWithMultiStatements(t *testing.T) {
	cases := map[string]string{
		"u:p@tcp(h:3306)/db":                      "u:p@tcp(h:3306)/db?multiStatements=true",
		"u:p@tcp(h:3306)/db?parseTime=true":       "u:p@tcp(h:3306)/db?parseTime=true&multiStatements=true",
		"u:p@tcp(h:3306)/db?multiStatements=true": "u:p@tcp(h:3306)/db?multiStatements=true",
	}
	for in, want := range cases {
		if got := withMultiStatements(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

var fileRe = regexp.MustCompile(`^(\d{6})_[a-z0-9_]+\.(up|down)\.sql$`)

// 每个迁移都必须成对出现、编号连续，避免漏写 down 或编号冲突。
func TestMigrationFilesArePaired(t *testing.T) {
	entries, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	ups, downs := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		m := fileRe.FindStringSubmatch(e)
		if m == nil {
			t.Errorf("bad migration file name: %s", e)
			continue
		}
		base := strings.TrimSuffix(strings.TrimSuffix(e, ".up.sql"), ".down.sql")
		if m[2] == "up" {
			ups[base] = true
		} else {
			downs[base] = true
		}
	}
	var bases []string
	for b := range ups {
		bases = append(bases, b)
		if !downs[b] {
			t.Errorf("missing down migration for %s", b)
		}
	}
	for b := range downs {
		if !ups[b] {
			t.Errorf("missing up migration for %s", b)
		}
	}
	sort.Strings(bases)
	for i, b := range bases {
		if want := fmt.Sprintf("%06d", i+1); b[:6] != want {
			t.Errorf("migration numbers must be contiguous: got %s, want prefix %s", b, want)
		}
	}
}

// 业务表必须带 tenant_id（ADR 0001）；例外表显式列出。
func TestBusinessTablesHaveTenantID(t *testing.T) {
	exempt := map[string]bool{"tenants": true, "payment_callbacks": true, "reconciliation_runs": true}
	tenantColRe := regexp.MustCompile(`(?m)^\s*tenant_id\s+BIGINT UNSIGNED NOT NULL`)
	createRe := regexp.MustCompile("(?s)CREATE TABLE (\\w+) \\((.*?)\\) ENGINE")
	ups, _ := fs.Glob(migrations.FS, "*.up.sql")
	n := 0
	for _, f := range ups {
		b, _ := fs.ReadFile(migrations.FS, f)
		for _, m := range createRe.FindAllStringSubmatch(string(b), -1) {
			n++
			table, body := m[1], m[2]
			if exempt[table] {
				continue
			}
			if !tenantColRe.MatchString(body) {
				t.Errorf("table %s must have tenant_id BIGINT UNSIGNED NOT NULL", table)
			}
		}
	}
	if n == 0 {
		t.Fatal("no CREATE TABLE statements found")
	}
}
