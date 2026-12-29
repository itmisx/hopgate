package database

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/config"
)

type user struct {
	t   *testing.T
	enc *json.Encoder
	dec *json.Decoder
	id  int
}

func login(t *testing.T, typ string) *user {
	t.Helper()
	return loginWith(t, typ, 0, "")
}

// loginWith returns somebody who must not do everything.
func loginWith(t *testing.T, typ string, deny access.Level, db string) *user {
	t.Helper()
	// Like root:password@127.0.0.1:3306. Tables are created in the database "hopgate_test".
	env := os.Getenv("HOPGATE_TEST_" + strings.ToUpper(typ))
	if env == "" {
		t.Skip("no " + typ + " server given")
	}
	account, addr, _ := strings.Cut(env, "@")
	name, pw, _ := strings.Cut(account, ":")
	svc := config.Service{Name: "db", Type: typ, Target: addr, Username: name, Password: pw, Database: db}
	if err := svc.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Open(ctx, svc, deny)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(40 * time.Second))
	return &user{t: t, enc: json.NewEncoder(c), dec: json.NewDecoder(c)}
}

func (u *user) recv() Response {
	u.t.Helper()
	var r Response
	if err := u.dec.Decode(&r); err != nil {
		u.t.Fatal(err)
	}
	return r
}

func (u *user) start(sql string) { u.id++; u.enc.Encode(Request{ID: u.id, Op: "run", SQL: sql}) }

func (u *user) run(sql string) (out []*Result, st Status) {
	u.t.Helper()
	u.start(sql)
	for {
		r := u.recv()
		if r.Type == "done" {
			return out, *r.Status
		}
		out = append(out, r.Result)
	}
}

// ok runs a script that must succeed and returns its last result.
func (u *user) ok(sql string) *Result {
	u.t.Helper()
	res, _ := u.run(sql)
	for _, r := range res {
		if r.Error != "" {
			u.t.Fatalf("%s: %s", r.SQL, r.Error)
		}
	}
	return res[len(res)-1]
}

func (u *user) ask(r Request) Response {
	u.t.Helper()
	u.id++
	r.ID = u.id
	u.enc.Encode(r)
	return u.recv()
}

// page runs a query for some of its rows and returns the first and last value
// in column 0, and the result.
func (u *user) page(sql string, offset, limit int) (string, string, *Result) {
	u.t.Helper()
	u.id++
	u.enc.Encode(Request{ID: u.id, Op: "run", SQL: sql, Offset: offset, Limit: limit})
	r := u.recv().Result
	u.recv()
	if r == nil || r.Error != "" || !r.Pageable || len(r.Rows) == 0 {
		u.t.Fatalf("page %d of %s: %+v", offset, sql, r)
	}
	return *r.Rows[0][0], *r.Rows[len(r.Rows)-1][0], r
}

// pages needs the table tmp with the numbers 1 to 5000 in column n, plus add.
func (u *user) pages(add int) {
	u.t.Helper()
	for _, q := range []struct {
		sql                 string
		offset, limit       int
		first, last, amount int
		more                bool
	}{
		{"SELECT * FROM tmp ORDER BY n", 0, 0, 1, 2000, 2000, true},
		{"SELECT * FROM tmp ORDER BY n", 2000, 2000, 2001, 4000, 2000, true},
		{"SELECT * FROM tmp ORDER BY n", 4000, 2000, 4001, 5000, 1000, false},
		{"SELECT * FROM tmp ORDER BY n", 4000, 1000, 4001, 5000, 1000, false},
		{"SELECT n, n FROM tmp ORDER BY n DESC", 100, 100, 4900, 4801, 100, true},
		{"SELECT * FROM tmp ORDER BY n LIMIT 150", 100, 100, 101, 150, 50, false},
		{"-- x\nWITH a AS (SELECT n FROM tmp) SELECT * FROM a ORDER BY n", 10, 5, 11, 15, 5, true},
	} {
		first, last, r := u.page(q.sql, q.offset, q.limit)
		if first != strconv.Itoa(q.first+add) || last != strconv.Itoa(q.last+add) || len(r.Rows) != q.amount || r.Truncated != q.more || r.Affected != int64(q.amount) {
			u.t.Errorf("%+v: %s to %s, %d rows, more %v, affected %d", q, first, last, len(r.Rows), r.Truncated, r.Affected)
		}
	}
}

func (u *user) stopsQuickly(sql string) {
	u.t.Helper()
	begin := time.Now()
	u.start(sql)
	time.Sleep(300 * time.Millisecond)
	u.enc.Encode(Request{Op: "cancel"})
	for u.recv().Type != "done" {
	}
	if d := time.Since(begin); d > 5*time.Second {
		u.t.Errorf("stopping took %v", d)
	}
}

func first(r *Result) string {
	if len(r.Rows) == 0 || r.Rows[0][0] == nil {
		return ""
	}
	return *r.Rows[0][0]
}

func TestMySQL(t *testing.T) {
	u := login(t, config.TypeMySQL)
	u.ok("DROP DATABASE IF EXISTS hopgate_test; CREATE DATABASE hopgate_test")
	if _, st := u.run("USE hopgate_test"); st.Database != "hopgate_test" {
		t.Errorf("status %+v", st)
	}
	u.ok("CREATE TABLE t (id INT PRIMARY KEY AUTO_INCREMENT, name VARCHAR(20) COMMENT '名字', b VARBINARY(4))")
	if r := u.ok("INSERT INTO t (name,b) VALUES ('甲;',x'00ff'),(NULL,NULL)"); r.Affected != 2 || r.Columns != nil {
		t.Errorf("insert %+v", r)
	}
	if r := u.ok("SELECT id, name, b FROM t"); len(r.Rows) != 2 || *r.Rows[0][1] != "甲;" || *r.Rows[0][2] != "0x00ff" || r.Rows[1][1] != nil || !r.Columns[0].Numeric || r.Columns[1].Numeric {
		t.Errorf("select %+v", r)
	}
	if r := u.ok("SELECT id FROM t WHERE id<0"); r.Columns == nil || len(r.Rows) != 0 {
		t.Errorf("empty %+v", r)
	}
	// The session is one and the same, and INSERT ... SELECT is not cut short.
	u.ok("SET @x=5; CREATE TEMPORARY TABLE tmp (n INT); SET SESSION cte_max_recursion_depth=1000000")
	if r := u.ok("INSERT INTO tmp WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM s WHERE n<5000) SELECT n+@x FROM s"); r.Affected != 5000 {
		t.Errorf("affected %d", r.Affected)
	}
	if r := u.ok("SELECT * FROM tmp"); len(r.Rows) != defaultRows || !r.Truncated {
		t.Errorf("%d rows, %v", len(r.Rows), r.Truncated)
	}
	if r := u.ok("SELECT * FROM tmp LIMIT 3000"); len(r.Rows) != defaultRows || !r.Truncated {
		t.Errorf("%d rows, %v", len(r.Rows), r.Truncated)
	}
	u.pages(5)
	if r := u.ok("INSERT INTO t (name) SELECT 'x' FROM tmp"); r.Affected != 5000 || r.Pageable {
		t.Errorf("insert after paging %+v", r)
	}
	u.ok("DELETE FROM t WHERE name='x'")
	if r := u.ok("DELIMITER //\nCREATE PROCEDURE p() BEGIN SELECT 1; SELECT 'zwei'; END//\nDELIMITER ;\nCALL p()"); first(r) != "zwei" {
		t.Errorf("call %+v", r)
	}
	if res, _ := u.run("SELECT 1; SELEC 2; SELECT 3"); len(res) != 2 || !strings.Contains(res[1].Error, "syntax") {
		t.Errorf("error %+v", res)
	}
	if res, _ := u.run("LOAD DATA LOCAL INFILE '/etc/passwd' INTO TABLE t"); res[0].Error == "" {
		t.Error("local files can be read")
	}
	u.stopsQuickly("SELECT SLEEP(20)")
	u.stopsQuickly("SELECT COUNT(*) FROM information_schema.COLUMNS a, information_schema.COLUMNS b, information_schema.COLUMNS c")
	if r := u.ok("SELECT @x"); first(r) != "5" {
		t.Error("session lost by stopping")
	}
	if r := u.ask(Request{Op: "tables", Schema: "hopgate_test"}); r.Error != "" || first(r.Result) != "t" {
		t.Errorf("tables %+v", r)
	}
	if r := u.ask(Request{Op: "columns", Schema: "hopgate_test", Table: "t"}); r.Error != "" || len(r.Result.Rows) != 3 || *r.Result.Rows[1][5] != "名字" {
		t.Errorf("columns %+v", r)
	}
	if r := u.ask(Request{Op: "tables", Schema: `x' OR '1'='1`}); r.Error != "" || len(r.Result.Rows) != 0 {
		t.Errorf("injection %+v", r)
	}
	id := first(u.ok("SELECT CONNECTION_ID()"))
	login(t, config.TypeMySQL).ok("KILL " + id)
	u.start("SELECT 1")
	if r := u.recv(); r.Result == nil || r.Result.Error == "" || u.dec.Decode(&r) == nil {
		t.Error("kill reported nothing")
	}
}

func TestPostgres(t *testing.T) {
	u := login(t, config.TypePostgres)
	u.ok("DROP DATABASE IF EXISTS hopgate_test; CREATE DATABASE hopgate_test") // not possible within a transaction
	if r := u.ask(Request{Op: "connect", Database: "hopgate_test"}); r.Error != "" || r.Status.Database != "hopgate_test" {
		t.Fatalf("connect %+v", r)
	}
	u.ok("CREATE TABLE t (id serial PRIMARY KEY, name text, b bytea); COMMENT ON COLUMN t.name IS '名字'")
	if r := u.ok("INSERT INTO t (name,b) VALUES ('甲;','\\x00ff'),(NULL,NULL)"); r.Affected != 2 || r.Columns != nil {
		t.Errorf("insert %+v", r)
	}
	if r := u.ok("SELECT * FROM t"); len(r.Rows) != 2 || *r.Rows[0][1] != "甲;" || *r.Rows[0][2] != `\x00ff` || r.Rows[1][1] != nil || !r.Columns[0].Numeric {
		t.Errorf("select %+v", r)
	}
	// Changes are complete although only some of their rows are shown.
	u.ok("CREATE TEMP TABLE tmp (n int)")
	if r := u.ok("INSERT INTO tmp SELECT generate_series(1,5000) RETURNING n"); len(r.Rows) != defaultRows || !r.Truncated {
		t.Errorf("returning %d", len(r.Rows))
	}
	if r := u.ok("SELECT count(*) FROM tmp"); first(r) != "5000" {
		t.Errorf("count %s", first(r))
	}
	u.pages(0)
	if r := u.ok("WITH i AS (INSERT INTO t (name) VALUES ('x') RETURNING id) SELECT * FROM i"); r.Pageable {
		t.Error("a change would be repeated")
	}
	u.ok("DELETE FROM t WHERE name='x'")
	if r := u.ok("SELECT * FROM generate_series(1,20000) a, generate_series(1,20000) b"); len(r.Rows) != defaultRows || !r.Truncated || r.Millis > 3000 {
		t.Errorf("huge %d %v %dms", len(r.Rows), r.Truncated, r.Millis)
	}
	if r := u.ok("DO $$ BEGIN RAISE NOTICE 'hallo'; END $$"); len(r.Notices) != 1 {
		t.Errorf("notices %+v", r)
	}
	if res, st := u.run("BEGIN; SELECT 1/0; SELECT 1"); len(res) != 2 || res[1].Error == "" || !st.InTx {
		t.Errorf("tx %+v %+v", res, st)
	}
	if r := u.ask(Request{Op: "tables", Schema: "public"}); r.Error != "" || first(r.Result) != "t" {
		t.Errorf("tables in failed transaction %+v", r)
	}
	if _, st := u.run("ROLLBACK"); st.InTx {
		t.Error("still in transaction")
	}
	if res, _ := u.run("COPY t FROM STDIN"); res[0].Error == "" {
		t.Error("copy in")
	}
	u.ok("COPY t TO STDOUT")
	u.stopsQuickly("SELECT pg_sleep(20)")
	if r := u.ok("SELECT count(*) FROM tmp"); first(r) != "5000" {
		t.Error("session lost by stopping")
	}
	if r := u.ask(Request{Op: "columns", Schema: "public", Table: "t"}); r.Error != "" || len(r.Result.Rows) != 3 || *r.Result.Rows[0][3] != "PRI" || *r.Result.Rows[1][5] != "名字" {
		t.Errorf("columns %+v", r)
	}
	u.start("SELECT pg_terminate_backend(pg_backend_pid())")
	if r := u.recv(); r.Result == nil || r.Result.Error == "" || u.dec.Decode(&r) == nil {
		t.Error("lost connection reported nothing")
	}
}

// refuses checks that each statement is stopped, by us or by the server.
func (u *user) refuses(statements ...string) {
	u.t.Helper()
	for _, sql := range statements {
		if res, st := u.run(sql); len(res) != 1 || res[0].Error == "" || st.InTx {
			u.t.Errorf("not refused: %s: %+v %+v", sql, res[0], st)
		}
	}
}

func TestLimitsMySQL(t *testing.T) {
	admin := login(t, config.TypeMySQL)
	admin.ok(`DROP DATABASE IF EXISTS hopgate_limits; CREATE DATABASE hopgate_limits; USE hopgate_limits;
		CREATE TABLE t (n INT); INSERT INTO t VALUES (1),(2),(3); SET GLOBAL log_bin_trust_function_creators=1;
		CREATE FUNCTION f() RETURNS INT DETERMINISTIC MODIFIES SQL DATA RETURN 1;
		DROP FUNCTION f;
		DELIMITER //
		CREATE FUNCTION f() RETURNS INT MODIFIES SQL DATA BEGIN DELETE FROM t; RETURN 1; END//
		DELIMITER ;`)
	rows := func() string { return first(admin.ok("SELECT COUNT(*) FROM hopgate_limits.t")) }

	reader := loginWith(t, config.TypeMySQL, access.Unclear, "hopgate_limits")
	if r := reader.ok("SELECT n FROM t ORDER BY n"); len(r.Rows) != 3 || !r.Pageable {
		t.Errorf("select %+v", r)
	}
	reader.ok("SHOW TABLES; DESC t; EXPLAIN SELECT * FROM t; USE hopgate_limits")
	reader.refuses("SELECT * FROM t FOR UPDATE", "DELETE FROM t", "INSERT INTO t VALUES (4)", "SELECT f()", "WITH a AS (SELECT 1) DELETE FROM t", "SELECT 1 /*! INTO OUTFILE '/tmp/wt' */",
		"SELECT 1 INTO OUTFILE '/tmp/wt'", "SELECT 1.5INTO OUTFILE '/tmp/wt'", "SELECT 1 --\x7f'\nINTO OUTFILE '/tmp/wt' -- '", "SET SESSION TRANSACTION READ WRITE", "COMMIT", "CALL p()", "TRUNCATE t", "EXPLAIN ANALYZE DELETE FROM t", "GRANT ALL ON *.* TO x")
	if n := rows(); n != "3" {
		t.Errorf("a reader left %s rows", n)
	}
	// Servers may read strings differently, which would hide a part of these.
	reader.ok(`SELECT 'a\'b', '中文'`)
	for _, mode := range []string{"NO_BACKSLASH_ESCAPES", "ANSI_QUOTES"} {
		old := first(admin.ok("SELECT @@GLOBAL.sql_mode"))
		admin.ok("SET GLOBAL sql_mode='" + mode + "'")
		odd := loginWith(t, config.TypeMySQL, access.Unclear, "hopgate_limits")
		admin.ok("SET GLOBAL sql_mode='" + old + "'")
		odd.ok("SELECT 'a', '中文'")
		odd.refuses(`SELECT 'a\' INTO OUTFILE '/tmp/hopgate' -- '`, `SELECT 1 AS "a\" INTO OUTFILE '/tmp/hopgate-2' -- "`)
	}
	reader.refuses("SELECT LOAD_FILE('/etc/passwd')")

	writer := loginWith(t, config.TypeMySQL, access.Delete, "hopgate_limits")
	writer.ok("INSERT INTO t VALUES (4); UPDATE t SET n=5 WHERE n=4; BEGIN; INSERT INTO t VALUES (6); COMMIT; ALTER TABLE t ADD c INT")
	writer.refuses("DELETE FROM t", "TRUNCATE t", "DROP TABLE t", "ALTER TABLE t DROP COLUMN c", "WITH a AS (SELECT 1) DELETE FROM t", "PREPARE s FROM 'DROP TABLE t'")
	odd := loginWith(t, config.TypeMySQL, access.Delete, "hopgate_limits")
	odd.ok("SET NAMES gbk")
	odd.refuses(`WITH a AS (SELECT '中\') DELETE FROM t WHERE n=1 -- '`)
	if n := rows(); n != "5" {
		t.Errorf("a writer left %s rows", n)
	}
	admin.ok("DROP DATABASE hopgate_limits")
}

func TestLimitsPostgres(t *testing.T) {
	admin := login(t, config.TypePostgres)
	admin.ok("DROP DATABASE IF EXISTS hopgate_limits; CREATE DATABASE hopgate_limits")
	if r := admin.ask(Request{Op: "connect", Database: "hopgate_limits"}); r.Error != "" {
		t.Fatal(r.Error)
	}
	admin.ok("CREATE TABLE t (n int); INSERT INTO t VALUES (1),(2),(3); CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'DELETE FROM t RETURNING 1'")
	rows := func() string { return first(admin.ok("SELECT count(*) FROM t")) }

	reader := loginWith(t, config.TypePostgres, access.Unclear, "postgres")
	// The limits last when the database is changed.
	if r := reader.ask(Request{Op: "connect", Database: "hopgate_limits"}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r := reader.ok("SELECT n FROM t ORDER BY n"); len(r.Rows) != 3 || !r.Pageable {
		t.Errorf("select %+v", r)
	}
	reader.ok("SHOW search_path; EXPLAIN ANALYZE SELECT * FROM t; TABLE t; SELECT set_config('default_transaction_read_only','off',false)")
	reader.refuses("DELETE FROM t", "INSERT INTO t VALUES (4)", "SELECT f()", "WITH a AS (DELETE FROM t RETURNING *) SELECT * FROM a", "SELECT * INTO u FROM t",
		"SET TRANSACTION READ WRITE", "SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE", "COMMIT", "END", "COPY t TO PROGRAM 'cat'", "DO $$ BEGIN DELETE FROM t; END $$",
		"SELECT pg_terminate_backend(1)", `SELECT U&"pg\005fterminate_backend"(1)`, "SELECT pg_stat_reset()", "SELECT nextval('x')", "EXPLAIN ANALYZE DELETE FROM t", "SELECT set_config('transaction_read_only','off',true), f()", "SELECT 1; DELETE FROM t"[10:])
	if n := rows(); n != "3" {
		t.Errorf("a reader left %s rows", n)
	}
	reader.ok(`SELECT 'a\', '中文'`)
	odd := loginWith(t, config.TypePostgres, access.Delete, "hopgate_limits")
	odd.ok("SELECT set_config('standard_conforming_strings','off',false)")
	odd.refuses(`WITH a AS (SELECT '\''), b AS (DELETE FROM t RETURNING n) SELECT n, '' FROM b`)
	reader.stopsQuickly("SELECT pg_sleep(20)")
	reader.ok("SELECT 1")

	writer := loginWith(t, config.TypePostgres, access.Delete, "hopgate_limits")
	writer.ok("INSERT INTO t VALUES (4); UPDATE t SET n=5 WHERE n=4; BEGIN; INSERT INTO t VALUES (6); COMMIT; ALTER TABLE t ADD c int")
	writer.refuses("DELETE FROM t", "TRUNCATE t", "DROP TABLE t", "ALTER TABLE t DROP COLUMN c", "WITH a AS (DELETE FROM t RETURNING *) SELECT * FROM a", "DO $$ BEGIN DELETE FROM t; END $$")
	writer.refuses("COPY (DELETE FROM t RETURNING *) TO STDOUT", `EXPLAIN ("analyze") DELETE FROM t WHERE n>0`, "WITH a AS (SELECT 1) --\rDELETE FROM t WHERE n>0")
	if n := rows(); n != "5" {
		t.Errorf("a writer left %s rows", n)
	}
}

// A row that is too large ends the session, not the program.
func testLarge(t *testing.T, typ string, setup string, rows ...string) {
	for _, sql := range rows {
		u := login(t, typ)
		if setup != "" {
			login(t, typ).ok(setup)
			u = login(t, typ)
		}
		if r := u.ok("SELECT repeat('x', 30000000), repeat('x', 30000000) UNION ALL SELECT repeat('y', 30000000), repeat('y', 30000000)"); len(r.Rows) != 2 {
			t.Errorf("%d rows", len(r.Rows))
		}
		u.start(sql)
		if r := u.recv(); r.Result == nil || r.Result.Error != errTooLarge {
			t.Errorf("%s: %+v", sql, r)
		}
		var r Response
		if u.dec.Decode(&r) == nil {
			t.Errorf("%s: still connected", sql)
		}
	}
}

func TestLargeMySQL(t *testing.T) {
	testLarge(t, config.TypeMySQL, "SET GLOBAL max_allowed_packet=1073741824", "SELECT repeat('x', 100000000)", "SELECT repeat('x', 60000000), repeat('x', 60000000)")
}

func TestLargePostgres(t *testing.T) {
	testLarge(t, config.TypePostgres, "", "SELECT repeat('x', 100000000)", "SELECT repeat('x', 60000000), repeat('x', 60000000)")
}

func TestDecoder(t *testing.T) {
	ok := `"` + strings.Repeat("a", 20<<20) + `"`
	d := NewDecoder(strings.NewReader(strings.Repeat(ok, 5)))
	var s string
	for range 5 {
		if err := d.Decode(&s); err != nil {
			t.Fatal(err)
		}
	}
	if NewDecoder(strings.NewReader(`"`+strings.Repeat("a", maxMessage)+`"`)).Decode(&s) == nil {
		t.Error("no limit")
	}
}

// Nobody changes a whole table by forgetting the condition.
func testCondition(t *testing.T, typ, db string) {
	for _, deny := range []access.Level{0, access.Delete} {
		u := loginWith(t, typ, deny, db)
		u.ok("CREATE TEMPORARY TABLE c (n int); INSERT INTO c VALUES (1),(2),(3)")
		res, _ := u.run("UPDATE c SET n=9; SELECT 1")
		if len(res) != 1 || !strings.Contains(res[0].Error, "UPDATE 语句缺少 WHERE") {
			t.Errorf("not refused: %+v", res[0])
		}
		if deny == 0 {
			if res, _ = u.run("DELETE FROM c"); !strings.Contains(res[0].Error, "DELETE 语句缺少 WHERE") {
				t.Errorf("not refused: %+v", res[0])
			}
		}
		u.ok("UPDATE c SET n=4 WHERE n=3")
		if got := first(u.ok("SELECT sum(n) FROM c")); got != "7" {
			t.Errorf("sum %s", got)
		}
	}
}

func TestConditionMySQL(t *testing.T) {
	login(t, "mysql").ok("CREATE DATABASE IF NOT EXISTS hopgate_test")
	testCondition(t, "mysql", "hopgate_test")
	// Another database, but the same session.
	u := loginWith(t, "mysql", 0, "")
	u.ok("SET @a=5")
	if r := u.ask(Request{Op: "connect", Database: "hopgate_test"}); r.Error != "" || r.Status == nil || r.Status.Database != "hopgate_test" {
		t.Errorf("%+v", r)
	}
	if got := first(u.ok("SELECT @a")); got != "5" {
		t.Errorf("a new session: %s", got)
	}
	if r := u.ask(Request{Op: "connect", Database: "no`pe"}); r.Error == "" {
		t.Error("switched to a database that doesn't exist")
	}
	if got := first(u.ok("SELECT DATABASE()")); got != "hopgate_test" {
		t.Error(got)
	}
}

func TestConditionPostgres(t *testing.T) { testCondition(t, "postgres", "") }
