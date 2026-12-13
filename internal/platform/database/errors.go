package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"syscall"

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

// unavailableCodes 是表示连接不可用（而非 SQL 本身出错）的服务端错误码。
var unavailableCodes = map[uint16]bool{
	1040: true, // ER_CON_COUNT_ERROR：连接数已满
	1053: true, // ER_SERVER_SHUTDOWN：服务端正在关闭
	1152: true, // ER_ABORTING_CONNECTION
	1927: true, // ER_CONNECTION_KILLED：连接被 KILL
	3169: true, // ER_SESSION_WAS_KILLED
	4031: true, // ER_CLIENT_INTERACTION_TIMEOUT：wait_timeout 到期被服务端断开
}

// IsUnavailable 判断是否为数据库连接类错误：连接被拒绝或中断、服务端关闭或连接数已满、
// 等待连接或查询超时。这类错误发生时，事务要么从未开始，要么随连接断开被服务端回滚；
// 唯一不确定的是 COMMIT 已发出但未收到响应，此时事务可能已提交，客户端须用同一个
// Idempotency-Key 重试（幂等键在同一事务内落库，重试会得到已有结果）。
//
// 锁冲突（IsDeadlock）、业务错误、语法或约束错误不属于此类。
func IsUnavailable(err error) bool {
	if err == nil || IsDeadlock(err) {
		return false
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return unavailableCodes[me.Number]
	}
	switch {
	case errors.Is(err, driver.ErrBadConn),
		errors.Is(err, mysql.ErrInvalidConn),
		errors.Is(err, sql.ErrConnDone),
		errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.ECONNREFUSED),
		errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.EPIPE),
		errors.Is(err, context.DeadlineExceeded):
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}
