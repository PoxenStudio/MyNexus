package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"

	"github.com/jackc/pgx/v5/stdlib"
)

// The service layer writes plain SQLite-style "?" placeholders (shared with the
// sqlite backend, see storage/sqlite). Postgres wants "$1, $2, ...". Rather than
// forking every query in internal/service for two placeholder styles, register a
// driver that rewrites "?" -> "$N" transparently around pgx's stdlib driver — the
// service layer stays backend-agnostic and only ever sees *sql.DB.
const driverName = "postgres-qmark"

func init() {
	sql.Register(driverName, &qmarkDriver{inner: stdlib.GetDefaultDriver()})
}

func rebind(query string) string {
	if !strings.Contains(query, "?") {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	for i := 0; i < len(query); {
		ch := query[i]
		switch {
		case ch == '\'':
			start := i
			i++
			for i < len(query) {
				if query[i] == '\'' {
					i++
					if i < len(query) && query[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
			b.WriteString(query[start:i])
		case ch == '"':
			start := i
			i++
			for i < len(query) {
				if query[i] == '"' {
					i++
					if i < len(query) && query[i] == '"' {
						i++
						continue
					}
					break
				}
				i++
			}
			b.WriteString(query[start:i])
		case ch == '-' && i+1 < len(query) && query[i+1] == '-':
			start := i
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			b.WriteString(query[start:i])
		case ch == '/' && i+1 < len(query) && query[i+1] == '*':
			start := i
			i += 2
			for i+1 < len(query) && !(query[i] == '*' && query[i+1] == '/') {
				i++
			}
			if i+1 < len(query) {
				i += 2
			} else {
				i = len(query)
			}
			b.WriteString(query[start:i])
		case ch == '$' && i+1 < len(query) && query[i+1] == '$':
			start := i
			end := strings.Index(query[i+2:], "$$")
			if end >= 0 {
				i = i + 2 + end + 2
				b.WriteString(query[start:i])
			} else {
				b.WriteString(query[start:])
				i = len(query)
			}
		case ch == '?':
			if i+1 < len(query) && (query[i+1] == '?' || query[i+1] == '&' || query[i+1] == '|') {
				b.WriteByte('?')
				b.WriteByte(query[i+1])
				i += 2
				continue
			}
			n++
			b.WriteByte('$')
			b.WriteString(itoa(n))
			i++
		default:
			b.WriteByte(ch)
			i++
		}
	}
	return b.String()
}

func itoa(n int) string {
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

type qmarkDriver struct{ inner driver.Driver }

func (d *qmarkDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &qmarkConn{Conn: c}, nil
}

// qmarkConn wraps a pgx stdlib connection, rewriting "?" placeholders to "$N"
// before delegating every query/exec/prepare path to the underlying connection.
type qmarkConn struct {
	driver.Conn
}

func (c *qmarkConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(rebind(query))
}

func (c *qmarkConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, rebind(query))
	}
	return c.Prepare(query)
}

func (c *qmarkConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *qmarkConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *qmarkConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *qmarkConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *qmarkConn) CheckNamedValue(nv *driver.NamedValue) error {
	if chk, ok := c.Conn.(driver.NamedValueChecker); ok {
		return chk.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *qmarkConn) ResetSession(ctx context.Context) error {
	if sr, ok := c.Conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

func (c *qmarkConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}
