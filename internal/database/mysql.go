package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/itmisx/hopgate/internal/config"
)

// Each returns the name first. Tables: kind. Columns: type, nullable, key,
// default, comment.
var mysqlQueries = map[string]string{
	"databases": "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA ORDER BY 1",
	"schemas":   "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA ORDER BY SCHEMA_NAME IN ('information_schema','mysql','performance_schema','sys'), 1",
	"tables":    "SELECT TABLE_NAME, IF(TABLE_TYPE LIKE '%VIEW', 'view', 'table') FROM information_schema.TABLES WHERE TABLE_SCHEMA=$schema ORDER BY 1",
	"columns":   "SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_KEY, COLUMN_DEFAULT, COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=$schema AND TABLE_NAME=$table ORDER BY ORDINAL_POSITION",
}

type mysqlConn struct {
	cfg    *mysql.Config
	db     *sql.DB
	c      *sql.Conn
	id     int64
	in     *limited
	limit  int // sql_select_limit of the session
	broken bool
}

type silent struct{}

func (silent) Print(...any) {}

// limitedConn is a connection that is read through a limit, as the driver has
// none of its own.
type limitedConn struct {
	net.Conn
	in *limited
}

func (c limitedConn) Read(b []byte) (int, error) { return c.in.Read(b) }

func openMySQL(ctx context.Context, cfg *mysql.Config) (*sql.DB, *sql.Conn, error) {
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, err
	}
	db := sql.OpenDB(connector)
	c, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, c, nil
}

func dialMySQL(ctx context.Context, svc config.Service, name string) (conn, error) {
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.User, cfg.Passwd, cfg.DBName = "tcp", svc.Addr(), svc.Username, svc.Password, name
	cfg.TLSConfig = "preferred"
	cfg.Timeout = 10 * time.Second
	cfg.Logger = silent{}
	m := &mysqlConn{cfg: cfg}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := svc.Dialer().DialContext(ctx, network, addr)
		if err != nil || m.in != nil { // that of cancel gets no rows
			return c, err
		}
		m.in = &limited{Reader: c}
		m.in.start()
		return limitedConn{c, m.in}, nil
	}
	db, c, err := openMySQL(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("mysql login: %w", err)
	}
	m.db, m.c = db, c
	if err = c.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&m.id); err != nil {
		m.close()
		return nil, err
	}
	return m, nil
}

func (m *mysqlConn) fail(res *Result, err error) *Result {
	m.broken = m.broken || errors.Is(err, driver.ErrBadConn) || errors.Is(err, mysql.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, context.Canceled)
	res.Error = err.Error()
	if m.broken {
		res.Error = "与数据库的连接已断开"
	}
	if m.in.left.Load() <= 0 {
		m.broken, res.Error = true, errTooLarge
	}
	return res
}

func (m *mysqlConn) exec(ctx context.Context, stmt string, skip, max int) *Result {
	res := &Result{skip: skip}
	m.in.start()
	// This only applies to plain SELECTs without a limit of their own, so that
	// looking at a huge table doesn't transfer all of it.
	if limit := skip + max + 1; limit != m.limit {
		if _, err := m.c.ExecContext(ctx, fmt.Sprintf("SET SESSION sql_select_limit=%d", limit)); err != nil {
			return m.fail(res, err)
		}
		m.limit = limit
	}
	rows, err := m.c.QueryContext(ctx, stmt)
	if err != nil {
		return m.fail(res, err)
	}
	defer rows.Close()
	for { // a CALL may return several sets; the last one with columns wins
		types, err := rows.ColumnTypes()
		if err != nil {
			return m.fail(res, err)
		}
		if len(types) > 0 {
			res.Columns, res.Rows, res.size, res.Truncated = nil, [][]*string{}, 0, false
			for _, t := range types {
				res.Columns = append(res.Columns, Column{t.Name(), isNumber(t.DatabaseTypeName())})
			}
		}
		raw := make([]sql.RawBytes, len(types))
		dest := make([]any, len(types))
		for i := range raw {
			dest[i] = &raw[i]
		}
		vals := make([][]byte, len(types))
		for ; rows.Next(); m.in.start() {
			if err := rows.Scan(dest...); err != nil {
				return m.fail(res, err)
			}
			for i := range raw {
				vals[i] = raw[i]
			}
			res.add(vals, max)
		}
		if err := rows.Err(); err != nil {
			return m.fail(res, err)
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return m.fail(res, err)
	}
	if res.Columns == nil {
		// Gone after the next statement, and the driver doesn't tell.
		if err := m.c.QueryRowContext(ctx, "SELECT ROW_COUNT()").Scan(&res.Affected); err != nil {
			return m.fail(res, err)
		}
		if res.Affected < 0 { // not a changing statement
			res.Affected = 0
		}
	} else {
		res.Affected = int64(len(res.Rows))
	}
	return res
}

func (m *mysqlConn) readOnly(ctx context.Context, stmt string, skip, max int) *Result {
	if _, err := m.c.ExecContext(ctx, "START TRANSACTION READ ONLY"); err != nil {
		return m.fail(&Result{}, err)
	}
	res := m.exec(ctx, stmt, skip, max)
	if m.broken {
		return res
	}
	if _, err := m.c.ExecContext(ctx, "ROLLBACK"); err != nil {
		return m.fail(res, err)
	}
	return res
}

// ambiguous asks every time, as there are many ways to change the settings.
func (m *mysqlConn) ambiguous(ctx context.Context, stmt string) bool {
	var mode, charset string
	if m.c.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client").Scan(&mode, &charset) != nil {
		return true
	}
	if strings.Contains(stmt, `\`) && (strings.Contains(mode, "NO_BACKSLASH_ESCAPES") || strings.Contains(mode, "ANSI_QUOTES")) {
		return true
	}
	// In others, like GBK, a backslash or a quote can be half of a character.
	return !strings.HasPrefix(charset, "utf8") && !slices.Contains([]string{"latin1", "ascii", "binary"}, charset)
}

func isNumber(typ string) bool {
	typ = strings.TrimPrefix(typ, "UNSIGNED ")
	return slices.Contains([]string{"TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "DECIMAL", "FLOAT", "DOUBLE", "YEAR"}, typ)
}

// cancel needs a second connection, there is no other way in MySQL.
func (m *mysqlConn) cancel(ctx context.Context) error {
	db, c, err := openMySQL(ctx, m.cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	defer c.Close()
	_, err = c.ExecContext(ctx, fmt.Sprintf("KILL QUERY %d", m.id))
	return err
}

func (m *mysqlConn) status(ctx context.Context) Status {
	var name sql.NullString
	_ = m.c.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&name)
	return Status{Database: name.String}
}

func (m *mysqlConn) lost() bool { return m.broken }

func (m *mysqlConn) close() {
	// Really close it: the pool would only wait for the running statement.
	_ = m.c.Raw(func(any) error { return driver.ErrBadConn })
	m.db.Close()
}
