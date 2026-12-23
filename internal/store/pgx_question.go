package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/stdlib"
)

var registerQuestionPostgresOnce sync.Once

func registerQuestionPostgresDriver() {
	registerQuestionPostgresOnce.Do(func() {
		sql.Register("pgx-question", questionDriver{inner: stdlib.GetDefaultDriver()})
	})
}

type questionDriver struct {
	inner driver.Driver
}

func (d questionDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return questionConn{Conn: conn}, nil
}

type questionConn struct {
	driver.Conn
}

func (c questionConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(rebindQuestion(query))
}

func (c questionConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if execer, ok := c.Conn.(driver.ExecerContext); ok {
		return execer.ExecContext(ctx, rebindQuestion(query), args)
	}
	return nil, driver.ErrSkip
}

func (c questionConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if queryer, ok := c.Conn.(driver.QueryerContext); ok {
		return queryer.QueryContext(ctx, rebindQuestion(query), args)
	}
	return nil, driver.ErrSkip
}

func (c questionConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := c.Conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c questionConn) Ping(ctx context.Context) error {
	if pinger, ok := c.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (c questionConn) CheckNamedValue(v *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(v)
	}
	return nil
}

func (c questionConn) ResetSession(ctx context.Context) error {
	if resetter, ok := c.Conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (c questionConn) IsValid() bool {
	if validator, ok := c.Conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

func (c questionConn) Close() error {
	if closer, ok := c.Conn.(io.Closer); ok {
		return closer.Close()
	}
	return c.Conn.Close()
}

func rebindQuestion(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 8)

	arg := 1
	inSingleQuote := false
	inDoubleQuote := false
	inLineComment := false
	inBlockComment := false

	for i := 0; i < len(query); i++ {
		ch := query[i]
		next := byte(0)
		if i+1 < len(query) {
			next = query[i+1]
		}

		if inLineComment {
			b.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			b.WriteByte(ch)
			if ch == '*' && next == '/' {
				b.WriteByte(next)
				i++
				inBlockComment = false
			}
			continue
		}
		if inSingleQuote {
			b.WriteByte(ch)
			if ch == '\'' {
				if next == '\'' {
					b.WriteByte(next)
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			b.WriteByte(ch)
			if ch == '"' {
				inDoubleQuote = false
			}
			continue
		}

		switch {
		case ch == '-' && next == '-':
			b.WriteByte(ch)
			b.WriteByte(next)
			i++
			inLineComment = true
		case ch == '/' && next == '*':
			b.WriteByte(ch)
			b.WriteByte(next)
			i++
			inBlockComment = true
		case ch == '\'':
			b.WriteByte(ch)
			inSingleQuote = true
		case ch == '"':
			b.WriteByte(ch)
			inDoubleQuote = true
		case ch == '?':
			b.WriteByte('$')
			b.WriteString(intString(arg))
			arg++
		default:
			b.WriteByte(ch)
		}
	}

	return b.String()
}

func intString(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
