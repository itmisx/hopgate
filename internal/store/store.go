// Package store keeps what the program has to remember in a database: users,
// services, settings and logins. That is SQLite in the data directory, or a
// MySQL or PostgreSQL server.
//
// It is little data and held in memory anyway, so each kind is a single value,
// mostly JSON, in a table that looks the same everywhere.
package store

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/itmisx/hopgate/internal/fsutil"
)

// Names of the values.
const (
	Users           = "users"
	OldAccount      = "account" // from when there was only one
	Cluster         = "cluster"
	OIDC            = "oidc"
	Sessions        = "sessions"
	LinkCert        = "link_cert"
	HostKeys        = "ssh_host_keys"
	ManagedHostKeys = "managed_ssh_host_keys"
)

// oldFiles are where these were before there was a database.
var oldFiles = map[string]string{
	Users: "users.json", OldAccount: "account.json", Cluster: "cluster.json", OIDC: "oidc.json", Sessions: "sessions.json",
	LinkCert: "link_cert.pem", HostKeys: "ssh_host_keys.json", ManagedHostKeys: "managed_ssh_host_keys.json",
}

const (
	sqliteFile = "hopgate.db"
	keyFile    = "secret.key"

	// owner names the instance that may write, see Claim.
	owner = "owner"

	timeout = 10 * time.Second
)

// These are shown to users.
var (
	ErrTaken       = errors.New("数据已由另一个实例接管，无法保存，请检查是否重复启动，或重启服务")
	ErrUnavailable = errors.New("数据库暂时不可用，请稍后重试，详情见服务日志")
)

type Store struct {
	db    *sql.DB
	kind  string
	log   *slog.Logger
	aead  cipher.AEAD // nil for SQLite, which only we can read anyway
	owner string      // empty for commands that work next to the server

	writers []*Writer
	closed  chan struct{}
}

// ParseURL checks an address like postgres://user:password@host/database. Errors
// do not contain it, because of the password.
func ParseURL(database string) error {
	_, _, err := connector(database)
	return err
}

func connector(database string) (kind string, open func() *sql.DB, err error) {
	bad := errors.New("must look like mysql://user:password@host:3306/database or postgres://user:password@host:5432/database, with special characters in the password percent-encoded")
	u, err := url.Parse(database)
	if err != nil || u.Hostname() == "" || u.User.Username() == "" || strings.Trim(u.Path, "/") == "" {
		return "", nil, bad
	}
	switch u.Scheme {
	case "mysql":
		cfg := mysql.NewConfig()
		cfg.Net, cfg.Addr = "tcp", u.Host
		if u.Port() == "" {
			cfg.Addr = net.JoinHostPort(u.Hostname(), "3306")
		}
		cfg.User, cfg.DBName = u.User.Username(), strings.Trim(u.Path, "/")
		cfg.Passwd, _ = u.User.Password()
		cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = timeout/2, timeout, timeout
		cfg.TLSConfig = "preferred"
		for k, v := range u.Query() {
			if k != "tls" || len(v) != 1 {
				return "", nil, fmt.Errorf("unknown parameter %q, only tls is supported for MySQL", k)
			}
			cfg.TLSConfig = v[0]
		}
		c, err := mysql.NewConnector(cfg)
		if err != nil {
			return "", nil, err
		}
		return "mysql", func() *sql.DB { return sql.OpenDB(c) }, nil
	case "postgres", "postgresql":
		cfg, err := pgx.ParseConfig(database)
		if err != nil {
			return "", nil, bad
		}
		cfg.ConnectTimeout = timeout / 2
		cfg.DefaultQueryExecMode = pgx.QueryExecModeExec // works with PgBouncer
		return "postgres", func() *sql.DB { return stdlib.OpenDB(*cfg) }, nil
	}
	return "", nil, bad
}

// Open connects to the database, or to SQLite in dir if there is none given. A
// new database gets what an earlier version, or SQLite, has kept in dir.
func Open(database, dir string, log *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if database == "" {
		s, err := openSQLite(filepath.Join(dir, sqliteFile), log)
		if err == nil {
			err = s.takeOver(dir, log)
		}
		return s.orClose(err)
	}
	kind, open, err := connector(database)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	s := &Store{db: open(), kind: kind, log: log, closed: make(chan struct{})}
	s.db.SetMaxOpenConns(4)
	s.db.SetConnMaxLifetime(3 * time.Minute)
	if err = s.create(); err == nil {
		if err = s.loadKey(filepath.Join(dir, keyFile)); err == nil {
			err = s.takeOver(dir, log)
		}
	}
	return s.orClose(err)
}

func (s *Store) orClose(err error) (*Store, error) {
	if err != nil {
		if s != nil {
			s.Close()
		}
		return nil, fmt.Errorf("database: %w", err)
	}
	return s, nil
}

func openSQLite(path string, log *slog.Logger) (*Store, error) {
	// Created here for the permissions, which the journal gets as well.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	// No WAL: one file is easier to copy, and that does not work on network drives.
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(full)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db, kind: "sqlite", log: log, closed: make(chan struct{})}
	return s, s.create()
}

// Memory returns an empty store that is gone once it is closed.
func Memory(log *slog.Logger) (*Store, error) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // every connection has a database of its own
	s := &Store{db: db, kind: "sqlite", log: log, closed: make(chan struct{})}
	return s.orClose(s.create())
}

// Close waits a moment for what is still being saved.
func (s *Store) Close() error {
	for _, w := range s.writers {
		w.Flush(5 * time.Second)
	}
	close(s.closed)
	return s.db.Close()
}

// failed puts what is wrong with the database into the log, as users need not
// see its address.
func (s *Store) failed(err error) error {
	s.log.Error("the database failed", "err", err)
	return ErrUnavailable
}

func (s *Store) create() error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	table := map[string]string{
		"sqlite":   "CREATE TABLE IF NOT EXISTS hopgate_state (name TEXT PRIMARY KEY, content TEXT NOT NULL)",
		"mysql":    "CREATE TABLE IF NOT EXISTS hopgate_state (name VARCHAR(64) PRIMARY KEY, content LONGBLOB NOT NULL) ENGINE=InnoDB",
		"postgres": "CREATE TABLE IF NOT EXISTS hopgate_state (name VARCHAR(64) PRIMARY KEY, content BYTEA NOT NULL)",
	}[s.kind]
	var there int
	if s.db.QueryRowContext(ctx, "SELECT count(*) FROM hopgate_state WHERE name='"+owner+"'").Scan(&there) == nil && there == 1 {
		return nil // may lack the right to create tables
	}
	if _, err := s.db.ExecContext(ctx, table); err != nil {
		return err
	}
	dual := ""
	if s.kind == "mysql" {
		dual = "FROM DUAL " // needed by older versions
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO hopgate_state (name, content) SELECT '"+owner+"', '' "+dual+"WHERE NOT EXISTS (SELECT 1 FROM hopgate_state WHERE name='"+owner+"')")
	return err
}

// q writes the parameters the way PostgreSQL wants them.
func (s *Store) q(query string) string {
	if s.kind == "postgres" {
		for i := 1; strings.Contains(query, "?"); i++ {
			query = strings.Replace(query, "?", fmt.Sprintf("$%d", i), 1)
		}
	}
	return query
}

// loadKey reads the key for what is in a database server, where others may look
// at it. The key stays in the data directory.
func (s *Store) loadKey(path string) error {
	all, err := s.sealed()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if len(all) > 0 {
			return fmt.Errorf("it holds data already, but %s to read that is missing: restore the file, or use an empty database and the import command", path)
		}
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		b = []byte(base64.StdEncoding.EncodeToString(key) + "\n")
		err = fsutil.WritePrivate(path, b)
	}
	if err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != 32 {
		return fmt.Errorf("%s is damaged", path)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	if s.aead, err = cipher.NewGCM(block); err != nil {
		return err
	}
	for name, b := range all {
		if _, err := s.unseal(name, b); err != nil {
			return fmt.Errorf("%s does not fit the data in it, which may belong to another cluster: every cluster needs a database of its own", path)
		}
	}
	return nil
}

func (s *Store) seal(name string, b []byte) any {
	if s.aead == nil {
		return string(b)
	}
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, b, []byte(name))
}

func (s *Store) unseal(name string, b []byte) ([]byte, error) {
	if s.aead == nil {
		return b, nil
	}
	n := s.aead.NonceSize()
	if len(b) < n {
		return nil, fmt.Errorf("%s in the database is damaged", name)
	}
	out, err := s.aead.Open([]byte{}, b[:n], b[n:], []byte(name))
	if err != nil {
		return nil, fmt.Errorf("%s in the database is damaged: %w", name, err)
	}
	return out, nil
}

func (s *Store) sealed() (map[string][]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, "SELECT name, content FROM hopgate_state WHERE name<>'"+owner+"'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string][]byte{}
	for rows.Next() {
		var name string
		var b []byte
		if err := rows.Scan(&name, &b); err != nil {
			return nil, err
		}
		all[name] = b
	}
	return all, rows.Err()
}

// All returns every value.
func (s *Store) All() (map[string][]byte, error) {
	all, err := s.sealed()
	if err != nil {
		return nil, s.failed(err)
	}
	for name, b := range all {
		if all[name], err = s.unseal(name, b); err != nil {
			return nil, err
		}
	}
	return all, nil
}

// Get returns a value, or nil if there is none.
func (s *Store) Get(name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var b []byte
	err := s.db.QueryRowContext(ctx, s.q("SELECT content FROM hopgate_state WHERE name=?"), name).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, s.failed(err)
	}
	return s.unseal(name, b)
}

// Put replaces a value.
func (s *Store) Put(name string, b []byte) error {
	return s.Update(name, func([]byte) ([]byte, error) { return b, nil })
}

// Update replaces a value by what f makes of it. Nobody else can change it in
// the meantime. f must not use the store.
func (s *Store) Update(name string, f func(old []byte) ([]byte, error)) error {
	return s.write(func(ctx context.Context, tx *sql.Tx) error {
		var old []byte
		err := tx.QueryRowContext(ctx, s.q("SELECT content FROM hopgate_state WHERE name=?"+s.lock()), name).Scan(&old)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return s.failed(err)
		}
		if !missing {
			if old, err = s.unseal(name, old); err != nil {
				return err
			}
		}
		b, err := f(old)
		if err != nil || !missing && bytes.Equal(old, b) {
			return err
		}
		if missing {
			_, err = tx.ExecContext(ctx, s.q("INSERT INTO hopgate_state (name, content) VALUES (?, ?)"), name, s.seal(name, b))
		} else {
			_, err = tx.ExecContext(ctx, s.q("UPDATE hopgate_state SET content=? WHERE name=?"), s.seal(name, b), name)
		}
		if err != nil {
			return s.failed(err)
		}
		return nil
	})
}

func (s *Store) lock() string {
	if s.kind == "sqlite" {
		return "" // transactions exclude each other from the beginning
	}
	return " FOR UPDATE"
}

// write runs f in a transaction, one at a time, unless somebody else has taken
// over.
func (s *Store) write(f func(ctx context.Context, tx *sql.Tx) error) error {
	if err := fsutil.Allowed(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return s.failed(err)
	}
	defer tx.Rollback()
	var now []byte
	if err := tx.QueryRowContext(ctx, "SELECT content FROM hopgate_state WHERE name='"+owner+"'"+s.lock()).Scan(&now); err != nil {
		return s.failed(err)
	}
	if s.owner != "" && string(now) != s.owner {
		return ErrTaken
	}
	if err := f(ctx, tx); err != nil {
		return err
	}
	if err := fsutil.Allowed(); err != nil { // the database may have been slow
		return err
	}
	if err := tx.Commit(); err != nil {
		return s.failed(err)
	}
	return nil
}

// Claim makes this the only instance that can write from now on. An earlier one
// that still runs would overwrite the changes of this one with what it has in
// memory.
func (s *Store) Claim() error {
	id := rand.Text()
	s.owner = ""
	err := s.write(func(ctx context.Context, tx *sql.Tx) error { return s.setOwner(ctx, tx, id) })
	if err == nil {
		s.owner = id
	}
	return err
}

func (s *Store) setOwner(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, s.q("UPDATE hopgate_state SET content=? WHERE name='"+owner+"'"), []byte(id))
	return err
}

// replace exchanges all values at once.
func (s *Store) replace(all map[string][]byte) error {
	return s.write(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM hopgate_state WHERE name<>'"+owner+"'"); err != nil {
			return err
		}
		for name, b := range all {
			if _, err := tx.ExecContext(ctx, s.q("INSERT INTO hopgate_state (name, content) VALUES (?, ?)"), name, s.seal(name, b)); err != nil {
				return err
			}
		}
		// Whoever is running has the old ones in memory.
		return s.setOwner(ctx, tx, rand.Text())
	})
}
