package database

import (
	"errors"

	"github.com/go-sql-driver/mysql"
)

// IsDuplicateKey 判断是否为唯一键冲突（MySQL 1062）。幂等与去重依赖它识别"已存在"。
func IsDuplicateKey(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

// IsDeadlock 判断是否为死锁或锁等待超时（1213 / 1205），调用方可整体重试事务。
func IsDeadlock(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}
