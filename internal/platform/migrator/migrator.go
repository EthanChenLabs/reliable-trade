// Package migrator 用 golang-migrate 执行内嵌的 SQL 迁移。
package migrator

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/mysql" // mysql 驱动
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// New 基于迁移文件系统与 MySQL DSN（go-sql-driver 格式）创建 migrate 实例。
// 会自动追加 multiStatements=true，以便单个迁移文件包含多条语句。
func New(files fs.FS, dsn string, log *slog.Logger) (*migrate.Migrate, error) {
	src, err := iofs.New(files, ".")
	if err != nil {
		return nil, fmt.Errorf("load migrations: %w", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, "mysql://"+withMultiStatements(dsn))
	if err != nil {
		return nil, fmt.Errorf("init migrate: %w", err)
	}
	m.Log = slogAdapter{log}
	return m, nil
}

// Up 执行全部未执行的迁移；没有新迁移时不视为错误。
func Up(m *migrate.Migrate) error {
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

func withMultiStatements(dsn string) string {
	if strings.Contains(dsn, "multiStatements=") {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&multiStatements=true"
	}
	return dsn + "?multiStatements=true"
}

type slogAdapter struct{ l *slog.Logger }

func (a slogAdapter) Printf(format string, v ...any) {
	a.l.Info(strings.TrimSpace(fmt.Sprintf(format, v...)))
}
func (a slogAdapter) Verbose() bool { return false }
