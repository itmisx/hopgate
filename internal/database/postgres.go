package database

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/itmisx/hopgate/internal/config"
)

var postgresQueries = map[string]string{
	"databases": "SELECT datname FROM pg_catalog.pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1",
	"schemas": `SELECT nspname FROM pg_catalog.pg_namespace WHERE nspname !~ '^pg_(toast|temp)'
		ORDER BY nspname IN ('pg_catalog','information_schema'), nspname <> 'public', nspname`,
	"tables": `SELECT c.relname, CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $schema AND c.relkind IN ('r','p','v','m','f') ORDER BY 1`,
	"columns": `SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod),
		CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END,
		CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_index i WHERE i.indrelid = c.oid AND i.indisprimary AND a.attnum = ANY(i.indkey)) THEN 'PRI' ELSE '' END,
		pg_catalog.pg_get_expr(d.adbin, d.adrelid), pg_catalog.col_description(c.oid, a.attnum)
		FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid = a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE n.nspname = $schema AND c.relname = $table AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`,
}

type postgresConn struct {
	c       *pgconn.PgConn
	db      string
	notices []string
}

func dialPostgres(ctx context.Context, svc config.Service, name string) (conn, error) {
	if name == "" {
		name = "postgres"
	}
	u := url.URL{
		Scheme: "postgres", Host: svc.Addr(), User: url.UserPassword(svc.Username, svc.Password), Path: "/" + name,
		RawQuery: "sslmode=prefer&connect_timeout=10&application_name=hopgate",
	}
	cfg, err := pgconn.ParseConfig(u.String())
	if err != nil {
		return nil, err
	}
	cfg.DialFunc = svc.Dialer().DialContext
	cfg.MaxProtocolMessageBodyLen = maxMessage
	p := &postgresConn{db: name}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if len(p.notices) < 100 {
			p.notices = append(p.notices, n.Severity+": "+n.Message)
		}
	}
	if p.c, err = pgconn.ConnectConfig(ctx, cfg); err != nil {
		return nil, fmt.Errorf("postgres login: %w", err)
	}
	// Without an ORDER BY, large tables would otherwise be read from a different
	// position every time, which mixes up the pages.
	p.c.Exec(ctx, "SET synchronize_seqscans = off").Close()
	if p.c.IsClosed() {
		return nil, errors.New("postgres login: connection lost")
	}
	return p, nil
}

// exec uses the extended protocol, because it can limit the number of rows:
// changes are made completely, but only that many rows are computed and sent.
func (p *postgresConn) exec(ctx context.Context, stmt string, skip, max int) *Result {
	res := &Result{skip: skip}
	p.notices = nil
	fail := func(err error) *Result {
		res.Error = err.Error()
		if tooLarge := (*pgproto3.ExceededMaxBodyLenErr)(nil); errors.As(err, &tooLarge) {
			p.close()
			res.Error = errTooLarge
		} else if p.c.IsClosed() {
			res.Error = "与数据库的连接已断开：" + res.Error
		}
		return res
	}
	f := p.c.Frontend()
	f.SendParse(&pgproto3.Parse{Query: stmt})
	f.SendBind(&pgproto3.Bind{})
	f.SendDescribe(&pgproto3.Describe{ObjectType: 'P'})
	f.SendExecute(&pgproto3.Execute{MaxRows: uint32(skip + max + 1)})
	f.SendSync(&pgproto3.Sync{})
	if err := f.Flush(); err != nil {
		p.close()
		return fail(err)
	}
	for {
		m, err := p.c.ReceiveMessage(ctx)
		if err != nil {
			return fail(err)
		}
		switch m := m.(type) {
		case *pgproto3.RowDescription:
			res.Rows = [][]*string{}
			for _, d := range m.Fields {
				numeric := slices.Contains([]uint32{20, 21, 23, 26, 700, 701, 790, 1700}, d.DataTypeOID)
				res.Columns = append(res.Columns, Column{string(d.Name), numeric})
			}
		case *pgproto3.DataRow:
			res.add(m.Values, max)
		case *pgproto3.CommandComplete:
			tag := pgconn.NewCommandTag(string(m.CommandTag))
			res.Affected = tag.RowsAffected()
			if tag.Select() && res.Columns != nil {
				res.Affected = int64(len(res.Rows)) // without the skipped ones
			}
		case *pgproto3.PortalSuspended:
			res.Affected = int64(len(res.Rows))
		case *pgproto3.ErrorResponse:
			res.Error = pgconn.ErrorResponseToPgError(m).Error()
			if m.Detail != "" {
				res.Error += "\n" + m.Detail
			}
			if m.Hint != "" {
				res.Error += "\n" + m.Hint
			}
		case *pgproto3.CopyInResponse:
			// The server ignored our Sync while it was waiting for data.
			f.Send(&pgproto3.CopyFail{Message: "COPY FROM STDIN is not supported here"})
			f.SendSync(&pgproto3.Sync{})
			if err := f.Flush(); err != nil {
				p.close()
				return fail(err)
			}
		case *pgproto3.CopyOutResponse:
			res.Notices = append(res.Notices, "COPY TO STDOUT 的内容无法显示，请改用 SELECT")
		case *pgproto3.ReadyForQuery:
			res.Notices = append(res.Notices, p.notices...)
			return res
		}
	}
}

// readOnly also undoes what a query may have set with set_config.
func (p *postgresConn) readOnly(ctx context.Context, stmt string, skip, max int) *Result {
	if err := p.c.Exec(ctx, "BEGIN READ ONLY").Close(); err != nil {
		return &Result{Error: err.Error()}
	}
	res := p.exec(ctx, stmt, skip, max)
	if err := p.c.Exec(ctx, "ROLLBACK").Close(); err != nil && res.Error == "" {
		res.Error = err.Error()
	}
	return res
}

func (p *postgresConn) ambiguous(_ context.Context, stmt string) bool {
	return strings.Contains(stmt, `\`) && p.c.ParameterStatus("standard_conforming_strings") != "on" || p.c.ParameterStatus("client_encoding") != "UTF8"
}

func (p *postgresConn) cancel(ctx context.Context) error { return p.c.CancelRequest(ctx) }

func (p *postgresConn) status(context.Context) Status {
	return Status{Database: p.db, InTx: p.c.TxStatus() != 'I'}
}

func (p *postgresConn) lost() bool { return p.c.IsClosed() }

func (p *postgresConn) close() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // don't wait for a running statement
	_ = p.c.Close(ctx)
}
