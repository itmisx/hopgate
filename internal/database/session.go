// Package database lets a user work with a database over a single byte stream,
// logged in with credentials that stay on this side of it.
package database

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/config"
)

const (
	defaultRows = 2000  // on a page
	maxRows     = 10000 // on a page
	maxOffset   = 1 << 30
	maxMetaRows = 20000    // tables or columns
	maxBytes    = 8 << 20  // on a page
	maxCell     = 64 << 10 // bytes
	maxMessage  = 64 << 20 // bytes of a row from the server, or of what the other side sends at once
	metaTimeout = 30 * time.Second
)

// Request is a line of JSON from the user.
type Request struct {
	ID int    `json:"id"`
	Op string `json:"op"` // run, cancel, connect, databases, schemas, tables, columns

	SQL      string `json:"sql,omitempty"`      // run
	Limit    int    `json:"limit,omitempty"`    // run: rows to return of each statement
	Offset   int    `json:"offset,omitempty"`   // run: rows to skip, for a pageable statement
	Database string `json:"database,omitempty"` // connect
	Schema   string `json:"schema,omitempty"`   // tables, columns
	Table    string `json:"table,omitempty"`    // columns
}

// Response is a line of JSON to the user. A run yields one result for every
// statement up to the first error, then done. Everything else yields one reply.
type Response struct {
	ID   int    `json:"id"`
	Type string `json:"type"` // result, done, reply

	Result *Result `json:"result,omitempty"`
	Error  string  `json:"error,omitempty"`  // reply
	Status *Status `json:"status,omitempty"` // done, and reply to connect
}

type Status struct {
	Database string `json:"database"`
	InTx     bool   `json:"inTx"` // PostgreSQL only
}

type Column struct {
	Name    string `json:"name"`
	Numeric bool   `json:"numeric,omitempty"`
}

type Result struct {
	SQL       string      `json:"sql"`
	Columns   []Column    `json:"columns,omitempty"` // none if it returned no rows by nature
	Rows      [][]*string `json:"rows,omitempty"`
	Truncated bool        `json:"truncated,omitempty"` // there are more rows
	Pageable  bool        `json:"pageable,omitempty"`  // can be run again to get other rows
	Affected  int64       `json:"affected"`
	Notices   []string    `json:"notices,omitempty"`
	Error     string      `json:"error,omitempty"`
	Millis    int64       `json:"ms"`

	size int
	skip int // rows still to leave out
}

// add keeps a row unless there are too many already. nil is NULL.
func (r *Result) add(row [][]byte, max int) {
	if r.skip > 0 {
		r.skip--
		return
	}
	if len(r.Rows) >= max || r.size >= maxBytes {
		r.Truncated = true
		return
	}
	out := make([]*string, len(row))
	for i, v := range row {
		if v == nil {
			continue
		}
		s := cell(v)
		out[i] = &s
		r.size += len(s)
	}
	r.Rows = append(r.Rows, out)
}

func cell(v []byte) string {
	n := len(v)
	if n > maxCell {
		v = v[:maxCell]
		for len(v) > maxCell-utf8.UTFMax && !utf8.RuneStart(v[len(v)-1]) {
			v = v[:len(v)-1]
		}
		v = v[:max(len(v)-1, 0)]
	}
	s := string(v)
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		s = "0x" + hex.EncodeToString(v)
	}
	if n > maxCell {
		s += fmt.Sprintf("…（共 %d 字节）", n)
	}
	return s
}

// errTooLarge is shown instead of a row that would take too much memory.
const errTooLarge = "单行数据超过 64 MB，已断开连接，请只查询需要的列，或截取其中的一部分"

// limited fails once more than maxMessage bytes have come since the last start.
type limited struct {
	io.Reader
	left atomic.Int64
}

func (l *limited) start() { l.left.Store(maxMessage) }

func (l *limited) Read(b []byte) (int, error) {
	left := l.left.Load()
	if left <= 0 {
		return 0, errors.New("message too large")
	}
	n, err := l.Reader.Read(b[:min(int64(len(b)), left)])
	l.left.Add(-int64(n))
	return n, err
}

// Decoder reads messages of this package. The other side cannot use up all
// memory with them.
type Decoder struct {
	in  *limited
	dec *json.Decoder
}

func NewDecoder(r io.Reader) *Decoder {
	in := &limited{Reader: r}
	return &Decoder{in, json.NewDecoder(in)}
}

func (d *Decoder) Decode(v any) error {
	d.in.start()
	return d.dec.Decode(v)
}

// conn is a session with a database server.
type conn interface {
	// exec runs one statement, skips some rows and keeps at most max of the rest.
	exec(ctx context.Context, sql string, skip, max int) *Result
	// readOnly is exec in a transaction that changes nothing.
	readOnly(ctx context.Context, sql string, skip, max int) *Result
	// ambiguous tells whether the server may see strings end elsewhere than
	// classify does, because of the settings of the session.
	ambiguous(ctx context.Context, sql string) bool
	// cancel stops the running statement but keeps the session.
	cancel(ctx context.Context) error
	status(ctx context.Context) Status
	lost() bool
	close()
}

func dial(ctx context.Context, svc config.Service, db string) (conn, error) {
	if svc.Type == config.TypeMySQL {
		return dialMySQL(ctx, svc, db)
	}
	return dialPostgres(ctx, svc, db)
}

// Open logs in and returns a connection that speaks Request and Response. deny
// is what the user must not do.
func Open(ctx context.Context, svc config.Service, deny access.Level) (net.Conn, error) {
	c, err := dial(ctx, svc, svc.Database)
	if err != nil {
		return nil, err
	}
	ours, theirs := net.Pipe()
	s := &session{svc: svc, deny: deny, db: svc.Database, conn: ours, main: c, enc: json.NewEncoder(ours)}
	s.ctx, s.end = context.WithCancel(context.Background())
	go s.serve()
	return theirs, nil
}

type session struct {
	svc  config.Service
	deny access.Level
	conn net.Conn
	ctx  context.Context
	end  context.CancelFunc

	sendMu sync.Mutex
	enc    *json.Encoder

	mu      sync.Mutex
	main    conn // for the user's statements
	db      string
	running bool
	stopped bool // the running script was cancelled

	// Browsing has its own session: it must work while a statement runs or a
	// transaction has failed.
	metaMu sync.Mutex
	meta   conn
}

func (s *session) send(r Response) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.enc.Encode(r) != nil {
		s.conn.Close()
	}
}

func (s *session) serve() {
	defer func() {
		s.end()
		s.conn.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.running {
			// Closing alone would let MySQL finish the statement.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.main.cancel(ctx)
		}
		s.main.close()
		s.metaMu.Lock()
		defer s.metaMu.Unlock()
		if s.meta != nil {
			s.meta.close()
		}
	}()
	dec := NewDecoder(s.conn)
	for {
		var r Request
		if dec.Decode(&r) != nil {
			return
		}
		switch r.Op {
		case "run", "connect":
			s.mu.Lock()
			busy := s.running
			s.running, s.stopped = true, busy && s.stopped
			s.mu.Unlock()
			if busy {
				s.send(Response{ID: r.ID, Type: "reply", Error: "有语句正在执行，请稍候"})
			} else if r.Op == "run" {
				go s.run(r)
			} else {
				go s.connect(r)
			}
		case "cancel":
			s.mu.Lock()
			c, running := s.main, s.running
			s.stopped = running
			s.mu.Unlock()
			if running {
				go func() {
					ctx, cancel := context.WithTimeout(s.ctx, metaTimeout)
					defer cancel()
					if err := c.cancel(ctx); err != nil {
						s.send(Response{ID: r.ID, Type: "reply", Error: "中止失败：" + err.Error()})
					}
				}()
			}
		default:
			go s.browse(r)
		}
	}
}

func (s *session) run(r Request) {
	s.mu.Lock()
	c := s.main
	s.mu.Unlock()
	limit := defaultRows
	if r.Limit > 0 {
		limit = min(r.Limit, maxRows)
	}
	stop := false
	for _, stmt := range split(r.SQL, s.svc.Type == config.TypeMySQL) {
		start := time.Now()
		again, skip := pageable(stmt), 0
		if again {
			skip = min(max(r.Offset, 0), maxOffset)
		}
		res := s.exec(c, stmt, skip, limit)
		res.Pageable = again && res.Columns != nil && res.Error == ""
		res.SQL, res.Millis = stmt, time.Since(start).Milliseconds()
		s.mu.Lock()
		stop = s.stopped
		s.mu.Unlock()
		if stop && res.Error != "" {
			res.Error = "已中止：" + res.Error
		}
		s.send(Response{ID: r.ID, Type: "result", Result: res})
		if c.lost() {
			s.conn.Close() // the session's state is gone, so don't pretend otherwise
			return
		}
		if res.Error != "" || stop {
			break
		}
	}
	st := c.status(s.ctx)
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
	s.send(Response{ID: r.ID, Type: "done", Status: &st})
}

// exec refuses what the user must not do, and what nobody means to do.
func (s *session) exec(c conn, stmt string, skip, limit int) *Result {
	mysql := s.svc.Type == config.TypeMySQL
	verb := unconditional(stmt, mysql)
	if s.deny == 0 {
		if verb != "" {
			return withoutCondition(verb)
		}
		return c.exec(s.ctx, stmt, skip, limit)
	}
	does := classify(stmt, mysql)
	readOnly := s.deny&access.Write != 0
	if readOnly && beyond(stmt, mysql) || !plain(stmt) && c.ambiguous(s.ctx, stmt) {
		does = access.Unclear
	}
	switch forbidden := does & s.deny; {
	case forbidden == 0:
	case does == access.Unclear:
		return &Result{Error: "已拦截：该语句须同时具备“SQL：修改数据”和“SQL：删除数据”权限，或无法判断其影响"}
	case forbidden&access.Delete != 0:
		return &Result{Error: "已拦截：当前账号无“SQL：删除数据”权限"}
	default:
		return &Result{Error: "已拦截：当前账号无“SQL：修改数据”权限"}
	}
	if verb != "" {
		return withoutCondition(verb)
	}
	// A statement that deletes is not held to a read-only transaction, or the
	// permission to delete would be worth nothing.
	if readOnly && does == access.Read {
		return c.readOnly(s.ctx, stmt, skip, limit)
	}
	return c.exec(s.ctx, stmt, skip, limit)
}

func withoutCondition(verb string) *Result {
	return &Result{Error: "已拦截：" + verb + " 语句缺少 WHERE 条件，将影响全表数据"}
}

// connect switches to another database, which in PostgreSQL takes a new session.
func (s *session) connect(r Request) {
	ctx, cancel := context.WithTimeout(s.ctx, metaTimeout)
	defer cancel()
	if s.svc.Type == config.TypeMySQL {
		s.use(ctx, r)
		return
	}
	c, err := dial(ctx, s.svc, r.Database)
	out := Response{ID: r.ID, Type: "reply"}
	s.metaMu.Lock()
	s.mu.Lock()
	switch {
	case err != nil:
		out.Error = err.Error()
	case s.ctx.Err() != nil:
		c.close()
	default:
		s.main.close()
		s.main, s.db = c, r.Database
		if s.meta != nil {
			s.meta.close()
			s.meta = nil
		}
		st := c.status(ctx)
		out.Status = &st
	}
	s.running = false
	s.mu.Unlock()
	s.metaMu.Unlock()
	s.send(out)
}

// use keeps the session with its transaction and temporary tables.
func (s *session) use(ctx context.Context, r Request) {
	s.mu.Lock()
	c := s.main
	s.mu.Unlock()
	out := Response{ID: r.ID, Type: "reply"}
	if res := c.exec(ctx, "USE `"+strings.ReplaceAll(r.Database, "`", "``")+"`", 0, 1); res.Error != "" {
		out.Error = res.Error
	} else {
		st := c.status(ctx)
		out.Status = &st
	}
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
	s.send(out)
	if c.lost() {
		s.conn.Close()
	}
}

func (s *session) browse(r Request) {
	res, err := s.lookup(r)
	if err == nil && res.Error != "" {
		err = errors.New(res.Error)
	}
	if err != nil {
		s.send(Response{ID: r.ID, Type: "reply", Error: err.Error()})
		return
	}
	s.send(Response{ID: r.ID, Type: "reply", Result: res})
}

func (s *session) lookup(r Request) (*Result, error) {
	queries := postgresQueries
	if s.svc.Type == config.TypeMySQL {
		queries = mysqlQueries
	}
	q, ok := queries[r.Op]
	if !ok {
		return nil, errors.New("unknown request")
	}
	q = strings.NewReplacer("$schema", literal(r.Schema, s.svc.Type), "$table", literal(r.Table, s.svc.Type)).Replace(q)
	ctx, cancel := context.WithTimeout(s.ctx, metaTimeout)
	defer cancel()
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.ctx.Err() != nil {
		return nil, s.ctx.Err()
	}
	if s.meta == nil || s.meta.lost() {
		s.mu.Lock()
		db := s.db
		s.mu.Unlock()
		c, err := dial(ctx, s.svc, db)
		if err != nil {
			return nil, err
		}
		s.meta = c
	}
	return s.meta.exec(ctx, q, 0, maxMetaRows), nil
}

func literal(s, typ string) string {
	if typ == config.TypeMySQL {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
