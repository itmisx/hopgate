package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itmisx/hopgate/internal/fsutil"
)

var quiet = slog.New(slog.DiscardHandler)

func open(t *testing.T, database, dir string) *Store {
	t.Helper()
	s, err := Open(database, dir, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s
}

func want(t *testing.T, s *Store, name, value string) {
	t.Helper()
	b, err := s.Get(name)
	if err != nil || value == "" && b != nil || string(b) != value {
		t.Errorf("%s is %q, %v, want %q", name, b, err, value)
	}
}

func put(t *testing.T, s *Store, name, value string) {
	t.Helper()
	if err := s.Put(name, []byte(value)); err != nil {
		t.Fatal(err)
	}
}

// server returns the address of a new database on a server for tests.
type server struct {
	name string
	new  func(t *testing.T) string
}

// servers are those that are there: HOPGATE_TEST_MYSQL and
// HOPGATE_TEST_POSTGRES look like user:password@host:port.
func servers() []server {
	var out []server
	add := func(kind, scheme, env, admin, options string) {
		at := os.Getenv(env)
		if at == "" {
			return
		}
		out = append(out, server{kind, func(t *testing.T) string {
			t.Helper()
			_, connect, err := connector(scheme + "://" + at + "/" + admin + options)
			if err != nil {
				t.Fatal(err)
			}
			db := connect()
			name := "hopgate_" + strings.ToLower(rand.Text()[:10])
			if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				drop := "DROP DATABASE " + name
				if kind == "postgres" {
					drop += " WITH (FORCE)"
				}
				if _, err := db.Exec(drop); err != nil {
					t.Error(err)
				}
				db.Close()
			})
			return scheme + "://" + at + "/" + name + options
		}})
	}
	add("mysql", "mysql", "HOPGATE_TEST_MYSQL", "mysql", "")
	add("postgres", "postgres", "HOPGATE_TEST_POSTGRES", "postgres", "?sslmode=prefer")
	return out
}

// everywhere runs a test with each kind of database.
func everywhere(t *testing.T, f func(t *testing.T, database string)) {
	t.Run("sqlite", func(t *testing.T) { t.Parallel(); f(t, "") })
	for _, s := range servers() {
		t.Run(s.name, func(t *testing.T) { t.Parallel(); f(t, s.new(t)) })
	}
}

func TestValues(t *testing.T) {
	t.Parallel()
	everywhere(t, func(t *testing.T, database string) {
		dir := filepath.Join(t.TempDir(), "a b?c#%41", "new")
		s := open(t, database, dir)
		want(t, s, Users, "")
		put(t, s, Users, `{"name":"张三 😀 \\ '"}`)
		put(t, s, Cluster, "1")
		put(t, s, Cluster, "2")
		put(t, s, Cluster, "2") // the same again
		big := strings.Repeat("0123456789", 300_000)
		put(t, s, Sessions, big)
		if err := s.Update(Cluster, func(old []byte) ([]byte, error) { return append(old, '3'), nil }); err != nil {
			t.Error(err)
		}
		failed := errors.New("no")
		if err := s.Update(Cluster, func([]byte) ([]byte, error) { return []byte("bad"), failed }); err != failed {
			t.Error(err)
		}
		if err := s.Update(OIDC, func(old []byte) ([]byte, error) {
			if old != nil {
				t.Errorf("%q", old)
			}
			return nil, failed
		}); err != failed {
			t.Error(err)
		}

		again := open(t, database, dir)
		want(t, again, Users, `{"name":"张三 😀 \\ '"}`)
		want(t, again, Cluster, "23")
		want(t, again, OIDC, "")
		want(t, again, Sessions, big)
		if all, err := again.All(); err != nil || len(all) != 3 {
			t.Errorf("%d values, %v", len(all), err)
		}
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if fi, _ := f.Info(); fi.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %v", f.Name(), fi.Mode())
			}
		}
	})
}

// Changes from several processes, like the server and a command, must not get lost.
func TestUpdatesAtTheSameTime(t *testing.T) {
	t.Parallel()
	everywhere(t, func(t *testing.T, database string) {
		dir := t.TempDir()
		a := open(t, database, dir)
		b := open(t, database, dir)
		put(t, a, Users, "")
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				s := a
				if i%2 == 0 {
					s = b
				}
				if err := s.Update(Users, func(old []byte) ([]byte, error) { return append(old, 'x'), nil }); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		want(t, a, Users, strings.Repeat("x", 20))
	})
}

func TestClaim(t *testing.T) {
	t.Parallel()
	everywhere(t, func(t *testing.T, database string) {
		dir := t.TempDir()
		first, command := open(t, database, dir), open(t, database, dir)
		if err := first.Claim(); err != nil {
			t.Fatal(err)
		}
		put(t, first, Users, "1")
		put(t, command, Users, "2")
		put(t, first, Users, "3")
		second := open(t, database, dir)
		put(t, first, Users, "4") // still at work until the other one is ready
		if err := second.Claim(); err != nil {
			t.Fatal(err)
		}
		if err := first.Put(Users, []byte("old")); err != ErrTaken {
			t.Errorf("both can write: %v", err)
		}
		put(t, second, Users, "5")
		want(t, first, Users, "5")
	})
}

func TestStandbyMustNotWrite(t *testing.T) {
	s := open(t, "", t.TempDir())
	put(t, s, Users, "1")
	lost := errors.New("lost the lease")
	defer func(f func() error) { fsutil.Allowed = f }(fsutil.Allowed)
	fsutil.Allowed = func() error { return lost }
	if err := s.Put(Users, []byte("2")); err != lost {
		t.Error(err)
	}
	n := 0
	fsutil.Allowed = func() error { // while saving
		if n++; n > 1 {
			return lost
		}
		return nil
	}
	if err := s.Put(Users, []byte("2")); err != lost {
		t.Error(err)
	}
	want(t, s, Users, "1")
}

func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range list {
		b, _ := os.ReadFile(filepath.Join(dir, f.Name()))
		name, _, migrated := strings.Cut(f.Name(), ".migrated-")
		if migrated {
			name += ".migrated"
		}
		out[name] = string(b)
	}
	return out
}

func TestTakesOverFiles(t *testing.T) {
	t.Parallel()
	everywhere(t, func(t *testing.T, database string) {
		dir := t.TempDir()
		for name, file := range oldFiles {
			if name != OldAccount {
				os.WriteFile(filepath.Join(dir, file), []byte("content of "+file), 0o600)
			}
		}
		os.WriteFile(filepath.Join(dir, "other.json"), []byte("other"), 0o600)
		s := open(t, database, dir)
		for name, file := range oldFiles {
			if name != OldAccount {
				want(t, s, name, "content of "+file)
			}
		}
		want(t, s, OldAccount, "")
		now := files(t, dir)
		if now["other.json"] != "other" || now["users.json"] != "" || now["users.json.migrated"] != "content of users.json" {
			t.Errorf("%v", now)
		}
		// Old files that appear later must not replace anything.
		os.WriteFile(filepath.Join(dir, "users.json"), []byte("late"), 0o600)
		want(t, open(t, database, dir), Users, "content of users.json")
	})
}

func TestMovesToServer(t *testing.T) {
	t.Parallel()
	for _, srv := range servers() {
		t.Run(srv.name, func(t *testing.T) {
			t.Parallel()
			dir, database := t.TempDir(), srv.new(t)
			s := open(t, "", dir)
			put(t, s, Users, "u")
			put(t, s, LinkCert, "c")
			s.Close()
			to := open(t, database, dir)
			want(t, to, Users, "u")
			want(t, to, LinkCert, "c")
			if now := files(t, dir); now["hopgate.db"] != "" || now["hopgate.db.migrated"] == "" {
				t.Error("the old database is not renamed")
			}
		})
	}
}

func TestEncryption(t *testing.T) {
	t.Parallel()
	for _, srv := range servers() {
		t.Run(srv.name, func(t *testing.T) {
			t.Parallel()
			dir, database := t.TempDir(), srv.new(t)
			s := open(t, database, dir)
			put(t, s, Users, "topsecret")
			put(t, s, Cluster, "topsecret")
			all, err := s.sealed()
			if err != nil || len(all) != 2 || bytes.Equal(all[Users], all[Cluster]) {
				t.Fatalf("%d values, %v", len(all), err)
			}
			for name, b := range all {
				if bytes.Contains(b, []byte("secret")) {
					t.Errorf("%s is readable", name)
				}
			}
			// Nobody can exchange values without the key.
			if _, err := s.db.Exec(s.q("UPDATE hopgate_state SET content=? WHERE name='users'"), all[Cluster]); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(Users); err == nil {
				t.Error("took a value from elsewhere")
			}
			if _, err := s.db.Exec(s.q("UPDATE hopgate_state SET content=? WHERE name='users'"), all[Users]); err != nil {
				t.Fatal(err)
			}

			key := filepath.Join(dir, keyFile)
			good, _ := os.ReadFile(key)
			if _, err := Open(database, t.TempDir(), quiet); err == nil || !strings.Contains(err.Error(), "is missing") {
				t.Errorf("without the key: %v", err)
			}
			other := t.TempDir()
			open(t, srv.new(t), other)
			if _, err := Open(database, other, quiet); err == nil || !strings.Contains(err.Error(), "a database of its own") {
				t.Errorf("another cluster: %v", err)
			}
			os.WriteFile(key, []byte("junk"), 0o600)
			if _, err := Open(database, dir, quiet); err == nil || !strings.Contains(err.Error(), "is damaged") {
				t.Errorf("damaged key: %v", err)
			}
			os.WriteFile(key, good, 0o600)
			want(t, open(t, database, dir), Users, "topsecret")
		})
	}
}

func TestExportImport(t *testing.T) {
	t.Parallel()
	everywhere(t, func(t *testing.T, database string) {
		dir := t.TempDir()
		s := open(t, database, dir)
		if err := s.Claim(); err != nil {
			t.Fatal(err)
		}
		cert := "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
		put(t, s, Users, `{"a": [1, "<&>"]}`)
		put(t, s, LinkCert, cert)
		put(t, s, Sessions, `{}`)
		b, err := s.Export("site-a")
		if err != nil {
			t.Fatal(err)
		}

		newDir := t.TempDir()
		to := open(t, "", newDir)
		from, saved, err := to.Import(b, "site-b", newDir)
		if err != nil || from != "site-a" || saved != "" {
			t.Errorf("%q %q %v", from, saved, err)
		}
		want(t, to, LinkCert, cert)
		want(t, to, Sessions, "")
		if got, _ := to.Get(Users); !strings.Contains(string(got), `"a"`) || !strings.Contains(string(got), `<&>`) && !strings.Contains(string(got), `\u003c\u0026\u003e`) {
			t.Errorf("%s", got)
		}

		// Back into the first one, while its server runs.
		put(t, to, Users, `{"b": 2}`)
		put(t, to, Cluster, `{}`)
		if b, err = to.Export("site-a"); err != nil {
			t.Fatal(err)
		}
		_, saved, err = open(t, database, dir).Import(b, "site-a", dir)
		if err != nil || saved == "" {
			t.Fatalf("%q %v", saved, err)
		}
		if old, _ := os.ReadFile(saved); !strings.Contains(string(old), `"a"`) {
			t.Errorf("saved %s", old)
		}
		if fi, _ := os.Stat(saved); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode())
		}
		want(t, s, Sessions, "")
		if err := s.Put(Users, []byte("old")); err != ErrTaken {
			t.Errorf("a running server can undo it: %v", err)
		}
	})
}

func TestImportRefuses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, "", dir)
	put(t, s, Users, `{"a":1}`)
	for _, in := range []string{
		``, `{}`, `[]`, `{"users":[]}`,
		`{"format":"hopgate-backup","version":2,"data":{"users":{}}}`,
		`{"format":"hopgate-backup","version":1,"data":{}}`,
		`{"format":"hopgate-backup","version":1,"data":{"owner":{}}}`,
		`{"format":"hopgate-backup","version":1,"data":{"sessions":{}}}`,
		`{"format":"hopgate-backup","version":1,"data":{"users":null}}`,
		`{"format":"hopgate-backup","version":1,"data":{"users":{}}`,
	} {
		if _, saved, err := s.Import([]byte(in), "x", dir); err == nil || saved != "" {
			t.Errorf("%s: %q, %v", in, saved, err)
		}
	}
	want(t, s, Users, `{"a":1}`)
}

func TestParseURL(t *testing.T) {
	t.Parallel()
	for in, ok := range map[string]bool{
		"mysql://u:p@h/db":                       true,
		"mysql://u:p%40%2F@h:3307/db?tls=true":   true,
		"mysql://u:p@h/db?tls=nonsense":          false,
		"mysql://u:hunter2@h/db?charset=utf8":    false,
		"postgres://u:p@h/db":                    true,
		"postgresql://u:p@h:1/db?sslmode=verify": false,
		"postgres://u:p@h/db?sslmode=require":    true,
		"postgres://u:hunter2@h":                 false,
		"postgres://h/db":                        false,
		"postgres://u:hunter2@h:x/db":            false,
		"mysql://u:hunter2%zz@h/db":              false,
		"u:hunter2@tcp(h:3306)/db":               false,
		"sqlite:///x":                            false,
		"hopgate.db":                             false,
	} {
		err := ParseURL(in)
		if (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("shows the password: %v", err)
		}
	}
	_, err := Open("postgres://u:hunter2@127.0.0.1:1/db", t.TempDir(), quiet)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("no server: %v", err)
	}
}

func TestDamagedSQLite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	junk := strings.Repeat("junk", 5000)
	os.WriteFile(filepath.Join(dir, sqliteFile), []byte(junk), 0o600)
	if _, err := Open("", dir, quiet); err == nil {
		t.Error("opened")
	}
	if now := files(t, dir); now[sqliteFile] != junk {
		t.Error("changed the damaged file")
	}
}

func TestWriter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, "", dir)
	w := s.Writer(Sessions, quiet)
	w.retry = 20 * time.Millisecond
	for i := range 200 {
		w.Put(fmt.Appendf(nil, "%d", i))
	}
	w.Flush(time.Minute)
	want(t, s, Sessions, "199")

	// The latest one gets there once the database works again.
	if _, err := s.db.ExecContext(context.Background(), "ALTER TABLE hopgate_state RENAME TO away"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(Users); err != ErrUnavailable {
		t.Error(err)
	}
	if _, err := s.Export("x"); err != ErrUnavailable {
		t.Error(err)
	}
	if err := s.Put(Users, nil); err != ErrUnavailable {
		t.Error(err)
	}
	w.Put([]byte("a"))
	w.Put([]byte("b"))
	begin := time.Now()
	w.Flush(100 * time.Millisecond)
	if d := time.Since(begin); d < 90*time.Millisecond || d > 5*time.Second {
		t.Errorf("waited for %v", d)
	}
	if _, err := s.db.ExecContext(context.Background(), "ALTER TABLE away RENAME TO hopgate_state"); err != nil {
		t.Fatal(err)
	}
	w.Flush(time.Minute)
	want(t, s, Sessions, "b")

	// It gives up if another instance is at work.
	if err := s.Claim(); err != nil {
		t.Fatal(err)
	}
	if err := open(t, "", dir).Claim(); err != nil {
		t.Fatal(err)
	}
	w.Put([]byte("c"))
	w.Flush(time.Minute)
	want(t, s, Sessions, "b")
}

func TestCloseSaves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := open(t, "", dir)
	s.Writer(Sessions, quiet).Put([]byte("last"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	want(t, open(t, "", dir), Sessions, "last")
}
