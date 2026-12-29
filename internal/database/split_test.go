package database

import (
	"slices"
	"testing"
)

func TestSplit(t *testing.T) {
	for _, x := range []struct {
		mysql bool
		in    string
		want  []string
	}{
		{true, "select 1; select 2", []string{"select 1", "select 2"}},
		{true, " ;; -- nothing;\n # x;\n/* ; */ ;", nil},
		{true, "select ';', \"a\\\";\", `;` ; select 'it''s;'", []string{"select ';', \"a\\\";\", `;`", "select 'it''s;'"}},
		{true, "select 5--1; select 2", []string{"select 5--1", "select 2"}},
		{true, "/*!40101 SET x=1 */;", []string{"/*!40101 SET x=1 */"}},
		{true, "DELIMITER //\ncreate procedure p() begin select 1; end//\ndelimiter ;\ncall p();", []string{"create procedure p() begin select 1; end", "call p()"}},
		{true, "drop table a; describe b", []string{"drop table a", "describe b"}},
		{false, "do $$ begin; end $$; select $a$;$$;$a$, a$b; select 2", []string{"do $$ begin; end $$", "select $a$;$$;$a$, a$b", "select 2"}},
		{false, `select '\'; select E'\';'; select type'\'; select 1`, []string{`select '\'`, `select E'\';'`, `select type'\'`, "select 1"}},
		{false, "/* a /* ; */ ; */ select 1 --;\n; select '没有结束;", []string{"/* a /* ; */ ; */ select 1 --;", "select '没有结束;"}},
	} {
		if got := split(x.in, x.mysql); !slices.Equal(got, x.want) {
			t.Errorf("split(%q) = %q, want %q", x.in, got, x.want)
		}
	}
}

func TestPageable(t *testing.T) {
	for stmt, want := range map[string]bool{
		"select 1":                                       true,
		"(SELECT 1) UNION (SELECT 2)":                    true,
		"/* a */ -- b\n# c\n SELECT 1":                   true,
		"SELECT * FROM t FOR UPDATE":                     true,
		"WITH a AS (SELECT 1) SELECT 1":                  true,
		"TABLE t":                                        true,
		"WITH a AS (DELETE FROM t RETURNING 1) SELECT 1": false,
		"INSERT INTO t VALUES (1) RETURNING id":          false,
		"/* SELECT */ DELETE FROM t":                     false,
		"CALL p()":                                       false,
		"EXPLAIN ANALYZE DELETE FROM t":                  false,
		"selection":                                      false,
	} {
		if got := pageable(stmt); got != want {
			t.Errorf("%s: %v", stmt, got)
		}
	}
}
