package database

import "testing"

func TestUnconditional(t *testing.T) {
	for _, c := range []struct{ sql, mysql, postgres string }{
		{"DELETE FROM t", "DELETE", "DELETE"},
		{"update t set a=1", "UPDATE", "UPDATE"},
		{"/* where */ DELETE FROM t -- where a=1", "DELETE", "DELETE"},
		{"UPDATE t SET a='where'", "UPDATE", "UPDATE"},
		{"UPDATE t SET a=(SELECT b FROM u WHERE u.id=t.id)", "UPDATE", "UPDATE"},
		{"UPDATE t SET a=(SELECT b FROM u WHERE u.id=t.id) WHERE id=1", "", ""},
		{"DELETE FROM t WHERE id IN (SELECT id FROM u)", "", ""},
		{"DELETE FROM t\nwhere\nid=1", "", ""},
		{"DELETE FROM t LIMIT 10", "DELETE", "DELETE"},
		{"DELETE a FROM a JOIN b ON a.id=b.id", "DELETE", "DELETE"},
		{"UPDATE t SET t.where=1", "UPDATE", "UPDATE"},
		{"UPDATE t SET a=1 WHERE CURRENT OF c", "", ""},
		{"WITH a AS (SELECT 1 WHERE true) DELETE FROM t", "DELETE", "DELETE"},
		{"WITH a AS (SELECT 1) UPDATE t SET n=1 WHERE n=2", "", ""},
		{"WITH a AS (DELETE FROM t RETURNING *) SELECT * FROM a WHERE x=1", "DELETE", "DELETE"},
		{"WITH a AS (DELETE FROM t WHERE x=1 RETURNING *) SELECT * FROM a", "", ""},
		{"INSERT INTO l WITH a AS (UPDATE t SET n=1 RETURNING *) SELECT * FROM a", "UPDATE", "UPDATE"},
		{"EXPLAIN DELETE FROM t", "", ""},
		{"EXPLAIN ANALYZE DELETE FROM t", "DELETE", "DELETE"},
		{"explain (analyze, buffers) update t set a=1", "UPDATE", "UPDATE"},
		{"EXPLAIN ANALYZE SELECT * FROM t FOR UPDATE", "", ""},
		{"ANALYZE DELETE FROM t", "DELETE", ""},
		{"SELECT * FROM t FOR UPDATE", "", ""},
		{"WITH a AS (SELECT 1) SELECT * FROM a FOR UPDATE", "", ""},
		{"SELECT (delete), (update) FROM t", "", ""},
		{"INSERT INTO t VALUES (1) ON DUPLICATE KEY UPDATE a=1", "", ""},
		{"INSERT INTO t VALUES (1) ON CONFLICT (id) DO UPDATE SET a=1", "", ""},
		{"MERGE INTO t USING s ON t.a=s.a WHEN MATCHED THEN DELETE", "", ""},
		{"CREATE TABLE t (a int REFERENCES u ON DELETE CASCADE)", "", ""},
		{"GRANT SELECT, UPDATE, DELETE ON t TO u", "", ""},
		{"CREATE PROCEDURE p() DELETE FROM t", "", ""},
		{"CREATE FUNCTION f() RETURNS void AS $$ DELETE FROM t $$ LANGUAGE sql", "", ""},
		{"CREATE TRIGGER x AFTER UPDATE ON t FOR EACH ROW EXECUTE FUNCTION f()", "", ""},
		{"DELETE FROM t WHERE", "", ""}, // the server refuses it
		{"TRUNCATE t", "", ""}, {"DROP TABLE t", "", ""}, {"", "", ""}, {")", "", ""},
	} {
		if got := unconditional(c.sql, true); got != c.mysql {
			t.Errorf("MySQL %q: %q", c.sql, got)
		}
		if got := unconditional(c.sql, false); got != c.postgres {
			t.Errorf("PostgreSQL %q: %q", c.sql, got)
		}
	}
}
