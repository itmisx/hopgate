package web

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// auditIndex makes the files of an audit log searchable. It only says where in
// them the events are, and is made anew if it is missing or damaged.
type auditIndex struct {
	log  *auditLog
	path string

	mu sync.Mutex // held while using db
	db *sql.DB    // opened when first needed
}

// auditIndexVersion has to change with the tables, or with what is in them.
const auditIndexVersion = "1"

// The id of an event is its place, see eventID, so the latest have the highest.
// text comes last because it may be long.
const auditTables = `
CREATE TABLE days (day INTEGER PRIMARY KEY, size INTEGER NOT NULL);
CREATE TABLE events (id INTEGER PRIMARY KEY, time INTEGER NOT NULL, user TEXT NOT NULL, kind TEXT NOT NULL, type TEXT NOT NULL, text TEXT NOT NULL);
CREATE INDEX events_user ON events (user);
CREATE INDEX events_kind ON events (kind);
CREATE INDEX events_type ON events (type);
PRAGMA user_version = ` + auditIndexVersion

// offsetBits is how much of an id is the position in the file of a day.
const offsetBits = 40

func dayNumber(day string) int64 {
	t, _ := time.Parse(auditDay, day)
	return t.Unix() / 86400
}

func dayName(n int64) string { return time.Unix(n*86400, 0).UTC().Format(auditDay) }

func eventID(day, offset int64) int64 { return day<<offsetBits | offset }

// use brings the index up to date and calls f. A damaged one is replaced.
func (x *auditIndex) use(f func(db *sql.DB) error) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	try := func() error {
		if err := x.open(); err != nil {
			return err
		}
		if err := x.update(); err != nil {
			return err
		}
		return f(x.db)
	}
	err := try()
	var e *sqlite.Error
	if errors.As(err, &e) && (e.Code()&0xff == sqlite3.SQLITE_CORRUPT || e.Code()&0xff == sqlite3.SQLITE_NOTADB) {
		x.log.log.Warn("the index of the audit log is damaged and will be made anew", "err", err)
		if err := x.remove(); err != nil {
			return err
		}
		err = try()
	}
	return err
}

func (x *auditIndex) remove() error {
	if x.db != nil {
		x.db.Close()
		x.db = nil
	}
	for _, name := range []string{x.path, x.path + "-journal"} {
		if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (x *auditIndex) open() error {
	if x.db != nil {
		return nil
	}
	for {
		// Created here for the permissions, which the journal gets as well.
		f, err := os.OpenFile(x.path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		f.Close()
		// No WAL, as it does not work on network drives.
		u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: x.path}).EscapedPath(), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(normal)&_pragma=temp_store(memory)"}
		if x.db, err = sql.Open("sqlite", u.String()); err != nil {
			return err
		}
		x.db.SetMaxOpenConns(1)
		var version string
		if err = x.db.QueryRow("PRAGMA user_version").Scan(&version); err == nil && version == "0" {
			_, err = x.db.Exec("BEGIN IMMEDIATE;" + auditTables + ";COMMIT")
			version = auditIndexVersion
		}
		if err != nil {
			x.db.Close()
			x.db = nil
			return err
		}
		if version == auditIndexVersion {
			return nil
		}
		if err := x.remove(); err != nil {
			return err
		}
	}
}

// update adds what was written to the files since the last time, and forgets
// those that are gone.
func (x *auditIndex) update() error {
	days, err := x.log.days()
	if err != nil {
		return err
	}
	known := map[int64]int64{}
	rows, err := x.db.Query("SELECT day, size FROM days")
	if err != nil {
		return err
	}
	for rows.Next() {
		var day, size int64
		if err := rows.Scan(&day, &size); err != nil {
			rows.Close()
			return err
		}
		known[day] = size
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range days {
		day := dayNumber(name)
		if err := x.updateDay(day, known[day]); err != nil {
			return err
		}
		delete(known, day)
	}
	for day := range known {
		if err := x.change(func(tx *sql.Tx) error { return forgetDay(tx, day) }); err != nil {
			return err
		}
	}
	return nil
}

func (x *auditIndex) change(f func(tx *sql.Tx) error) error {
	tx, err := x.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func forgetDay(tx *sql.Tx, day int64) error {
	_, err := tx.Exec("DELETE FROM events WHERE id >= ? AND id < ?; DELETE FROM days WHERE day = ?", eventID(day, 0), eventID(day+1, 0), day)
	return err
}

// updateDay continues where the file ended the last time.
func (x *auditIndex) updateDay(day, size int64) error {
	f, err := os.Open(x.log.file(dayName(day)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == size {
		return err
	}
	return x.change(func(tx *sql.Tx) error {
		// Another process may have been faster, although there should be none.
		if err := tx.QueryRow("SELECT coalesce(max(size), 0) FROM days WHERE day = ?", day).Scan(&size); err != nil {
			return err
		}
		if fi.Size() < size { // somebody has replaced it
			if err := forgetDay(tx, day); err != nil {
				return err
			}
			size = 0
		}
		if _, err := f.Seek(size, io.SeekStart); err != nil {
			return err
		}
		insert, err := tx.Prepare("INSERT INTO events (id, time, user, kind, type, text) VALUES (?, ?, ?, ?, ?, ?)")
		if err != nil {
			return err
		}
		defer insert.Close()
		for r := bufio.NewReaderSize(f, 1<<20); ; {
			line, err := r.ReadBytes('\n')
			if err == io.EOF { // an unfinished line is read again next time
				break
			}
			if err != nil {
				return err
			}
			id := eventID(day, size)
			size += int64(len(line))
			var e auditEvent
			if json.Unmarshal(line, &e) != nil { // cut off by a crash
				continue
			}
			if _, err := insert.Exec(id, e.Time.UnixMicro(), e.User, e.kind(), e.Type, e.searchText()); err != nil {
				return err
			}
		}
		_, err = tx.Exec("INSERT OR REPLACE INTO days (day, size) VALUES (?, ?)", day, size)
		return err
	})
}

// where is the condition for the events that match.
func (q auditSearch) where() (string, []any) {
	where, args := []string{"1"}, []any{}
	add := func(cond string, arg any) { where, args = append(where, cond), append(args, arg) }
	if q.before > 0 {
		add("id < ?", q.before)
	}
	// The days are what makes this fast.
	if !q.from.IsZero() {
		add("id >= ?", eventID(dayNumber(q.from.Local().Format(auditDay)), 0))
		add("time >= ?", q.from.UnixMicro())
	}
	if !q.to.IsZero() {
		add("id < ?", eventID(dayNumber(q.to.Local().Format(auditDay))+1, 0))
		add("time < ?", q.to.UnixMicro())
	}
	if q.user != "" {
		add("user = ?", q.user)
	}
	if q.kind != "" {
		add("kind = ?", q.kind)
	}
	if q.typ != "" {
		add("type = ?", q.typ)
	}
	if q.text != "" {
		add("instr(text, ?) > 0", strings.ToLower(q.text))
	}
	return strings.Join(where, " AND "), args
}

// count returns how many events match, but not more than limit.
func (x *auditIndex) count(q auditSearch, limit int) (n int, err error) {
	where, args := q.where()
	err = x.use(func(db *sql.DB) error {
		return db.QueryRow("SELECT count(*) FROM (SELECT 1 FROM events WHERE "+where+" LIMIT ?)", append(args, limit)...).Scan(&n)
	})
	return n, err
}

// find returns the ids of the latest events that match, one more than wanted
// if there are more.
func (x *auditIndex) find(q auditSearch) (ids []int64, err error) {
	where, args := q.where()
	args = append(args, q.max+1)
	err = x.use(func(db *sql.DB) error {
		ids = nil
		rows, err := db.Query("SELECT id FROM events WHERE "+where+" ORDER BY id DESC LIMIT ?", args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// userNames returns everybody there are events of. It jumps from one name to
// the next instead of reading all events.
func (x *auditIndex) userNames() (names []string, err error) {
	err = x.use(func(db *sql.DB) error {
		names = []string{}
		for last := ""; ; {
			var name sql.NullString
			if err := db.QueryRow("SELECT min(user) FROM events WHERE user > ?", last).Scan(&name); err != nil {
				return err
			}
			if !name.Valid {
				return nil
			}
			last = name.String
			names = append(names, last)
		}
	})
	return names, err
}

// read gets events from the files. Those that are gone meanwhile are left out.
func (a *auditLog) read(ids []int64) ([]auditEvent, error) {
	out := make([]auditEvent, 0, len(ids))
	var f *os.File
	var open int64
	defer func() { f.Close() }()
	r := bufio.NewReader(nil)
	for _, id := range ids {
		day, offset := id>>offsetBits, id&(1<<offsetBits-1)
		if f == nil || day != open {
			f.Close()
			var err error
			if f, err = os.Open(a.file(dayName(day))); errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, err
			}
			open = day
		}
		r.Reset(io.NewSectionReader(f, offset, 1<<offsetBits))
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		var e auditEvent
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

func (a *auditLog) file(day string) string { return filepath.Join(a.dir, day+".jsonl") }

// kind is how the console groups actions.
func (e *auditEvent) kind() string {
	switch k, _, _ := strings.Cut(e.Action, "."); k {
	case "terminal", "sql", "k8s", "web":
		return "use"
	default:
		return k
	}
}

func (e *auditEvent) searchText() string {
	return strings.ToLower(strings.Join([]string{e.User, e.Remote, e.Cluster, e.Service, e.Detail, e.Result}, "\n"))
}
