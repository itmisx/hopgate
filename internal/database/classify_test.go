package database

import (
	"testing"

	"github.com/itmisx/hopgate/internal/access"
)

func TestBeyond(t *testing.T) {
	for sql, want := range map[string][2]bool{ // MySQL, PostgreSQL
		"SELECT 1": {}, "SELECT u, pg_backend_pid() FROM pg_stat_activity": {}, "SELECT lu&\"a\"": {},
		"SELECT pg_terminate_backend(1)":                 {false, true},
		"SELECT U&\"pg\\005fterminate_backend\"(1)":      {false, true},
		"select u&\"pg!005fcancel_backend\" uescape '!'": {false, true},
		"SELECT pg_stat_reset()":                         {false, true},
		"SELECT pg_stat_reset_shared('bgwriter')":        {false, true},
		"SELECT pg_read_file('/etc/passwd')":             {false, true},
		"SELECT ts_stat('SELECT 1')":                     {false, true},
		"SELECT load_file('/etc/passwd')":                {true, false},
		"SELECT 1.5INTO OUTFILE '/tmp/x'":                {true, false},
		"SELECT 1 INTO\nDumpFile '/tmp/x'":               {true, false},
	} {
		if got := [2]bool{beyond(sql, true), beyond(sql, false)}; got != want {
			t.Errorf("%s: %v", sql, got)
		}
	}
}

func TestClassify(t *testing.T) {
	const r, w, d, x = access.Read, access.Write, access.Delete, access.Unclear
	for _, c := range []struct {
		sql             string
		mysql, postgres access.Level
	}{
		{"SELECT 1", r, r},
		{" -- delete\n(select * from t where a='drop table x' for update)", r, r},
		{"SELECT * FROM t FOR NO KEY UPDATE", r, r},
		{"with a as (select 1) select * from a for update", r, r},
		{"WITH a AS (DELETE FROM t RETURNING *) SELECT * FROM a", d, d},
		{"WITH a AS (SELECT 1) UPDATE t SET n=1", w, w},
		{"with a as (update t set n=1 returning *), b as (delete from t) select 1", x, x},
		{"SELECT * INTO OUTFILE '/tmp/x' FROM t", w, w},
		{"SELECT 1 /*! INTO OUTFILE '/tmp/x' */", x, r},
		{"SELECT 1 /*M! INTO OUTFILE '/tmp/x' */", x, r},
		{"SELECT 1.5INTO OUTFILE '/tmp/x'", w, w},
		{"SELECT 1e5INTO OUTFILE '/tmp/x'", w, w},
		{"SELECT 1 --\x7f'\nINTO OUTFILE '/tmp/x' -- '", w, w},
		{"SELECT 1 --\rINTO t", r, w}, // the comment ends there only in PostgreSQL
		{"SHOW TABLES", r, r},
		{"DESC t", r, r},
		{"EXPLAIN DELETE FROM t", r, r},
		{"EXPLAIN ANALYZE DELETE FROM t", d, d},
		{"explain (analyze, buffers) insert into t values (1)", w, w},
		{"EXPLAIN ANALYZE SELECT 1", r, r},
		{"EXPLAIN (\"analyze\") DELETE FROM t", r, x},
		{"EXPLAIN (SELECT \"a\" FROM t)", r, r},
		{"ANALYZE DELETE FROM t", x, x}, {"ANALYZE t", w, w},
		{"SET STATEMENT max_statement_time=1 FOR DELETE FROM t", x, x},
		{"COPY (DELETE FROM t RETURNING *) TO STDOUT", x, x}, {"COPY t FROM STDIN", w, w},
		{"INSERT INTO t VALUES ('delete')", w, w},
		{"INSERT INTO t WITH a AS (DELETE FROM u RETURNING *) SELECT * FROM a", x, x},
		{"MERGE INTO t USING s ON t.a=s.a WHEN MATCHED THEN DELETE", x, x},
		{"CREATE TABLE t (a int REFERENCES u ON DELETE CASCADE)", w, w},
		{"CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ DELETE FROM t $$ LANGUAGE sql", x, x},
		{"CREATE DEFINER=`a`@`b` TRIGGER x BEFORE INSERT ON t FOR EACH ROW SET @a=1", x, x},
		{"ALTER TABLE t ADD c int", w, w},
		{"ALTER TABLE t DROP COLUMN c", x, x},
		{"DROP TABLE t", d, d},
		{"/* x */ TRUNCATE t", d, d},
		{"SET @a = 1", w, w},
		{"SET sql_mode='NO_BACKSLASH_ESCAPES'", x, x},
		{"CALL p()", x, x},
		{"DO $$ BEGIN DELETE FROM t; END $$", x, x},
		{"PREPARE s FROM 'DROP TABLE t'", x, x},
		{"COPY t TO PROGRAM 'sh'", x, x},
		{"/* a /* b */ DELETE FROM t -- */ SELECT 1", d, r}, // nested only in PostgreSQL
		{"SELECT $$ a $$, $1; ", r, r},
		{"", x, x},
	} {
		if got := classify(c.sql, true); got != c.mysql {
			t.Errorf("MySQL %q: %d, want %d", c.sql, got, c.mysql)
		}
		if got := classify(c.sql, false); got != c.postgres {
			t.Errorf("PostgreSQL %q: %d, want %d", c.sql, got, c.postgres)
		}
	}
}
