package database

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/itmisx/hopgate/internal/access"
)

// classify tells what a statement does. It guards against mistakes, not
// against somebody who is out to destroy data: an UPDATE can do that as well.
// Whoever may only read is held to that by the server too, see session.exec.
func classify(stmt string, mysql bool) access.Level {
	w, ok := words(stmt, mysql)
	if !ok || len(w) == 0 {
		return access.Unclear
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(w, func(s string) bool { return slices.Contains(names, s) })
	}
	switch w[0] {
	case "EXPLAIN", "DESCRIBE", "DESC":
		if !mysql && quotedOption(stmt) {
			return access.Unclear
		}
		if !has("ANALYZE", "ANALYSE") {
			return access.Read
		}
		// Runs the statement.
		i := slices.IndexFunc(w, func(s string) bool { return s != w[0] && s != "ANALYZE" && known[s] != nil })
		if i < 0 {
			return access.Unclear
		}
		w = w[i:]
	}
	f := known[w[0]]
	if f == nil {
		return access.Unclear
	}
	return f(w)
}

// known are the statements that can be judged by their words. Missing are those
// that run what cannot be seen here: CALL, DO, EXECUTE, PREPARE and the like.
var known map[string]func(w []string) access.Level

func init() {
	always := func(l access.Level) func([]string) access.Level {
		return func([]string) access.Level { return l }
	}
	// Only WITH can contain others. FOR UPDATE just locks.
	query := func(w []string) access.Level {
		var l access.Level
		for i, s := range w {
			switch s {
			case "INTO": // a file or a new table
				l |= access.Write
			case "INSERT", "MERGE":
				if w[0] == "WITH" {
					l |= access.Write
				}
			case "UPDATE":
				if w[0] == "WITH" && w[i-1] != "FOR" && w[i-1] != "KEY" {
					l |= access.Write
				}
			case "DELETE":
				if w[0] == "WITH" {
					l |= access.Delete
				}
			}
		}
		return l
	}
	// A change that may also remove something.
	change := func(removing ...string) func([]string) access.Level {
		return func(w []string) access.Level {
			l := access.Write
			if slices.ContainsFunc(w[1:], func(s string) bool { return slices.Contains(removing, s) }) {
				l |= access.Delete
			}
			return l
		}
	}
	known = map[string]func([]string) access.Level{
		"SELECT": query, "WITH": query, "TABLE": query, "VALUES": query,
		"SHOW": always(access.Read), "USE": always(access.Read), "HELP": always(access.Read),

		"INSERT": change("DELETE"), "UPDATE": change("DELETE"), "REPLACE": change(), "MERGE": change("DELETE"),
		"ALTER": change("DROP", "TRUNCATE", "DISCARD"), "RENAME": change(), "GRANT": change(), "REVOKE": change(),
		"COMMENT": change(), "OPTIMIZE": change(), "VACUUM": change(), "REINDEX": change(), "REFRESH": change(),
		"ANALYZE": change("DELETE"), // MariaDB runs what follows
		"LOCK":    change(), "UNLOCK": change(),
		"BEGIN": change(), "START": change(), "COMMIT": change(), "ROLLBACK": change(), "SAVEPOINT": change(), "RELEASE": change(), "END": change(), "ABORT": change(),
		"DELETE": always(access.Delete), "TRUNCATE": always(access.Delete), "DROP": always(access.Delete),

		"CREATE": func(w []string) access.Level {
			// Code that does something later.
			for _, s := range w[1:min(len(w), 12)] {
				switch s {
				case "FUNCTION", "PROCEDURE", "TRIGGER", "EVENT", "RULE", "EXTENSION", "LANGUAGE":
					return access.Unclear
				case "TABLE", "VIEW", "INDEX", "DATABASE", "SCHEMA", "SEQUENCE", "TYPE", "USER", "ROLE":
					return access.Write
				}
			}
			return access.Write
		},
		"SET": func(w []string) access.Level {
			// MariaDB: SET STATEMENT ... FOR anything.
			if len(w) > 1 && w[1] == "STATEMENT" {
				return access.Unclear
			}
			// These change how strings are read, and thereby what is seen here.
			if slices.ContainsFunc(w, func(s string) bool { return s == "SQL_MODE" || s == "STANDARD_CONFORMING_STRINGS" }) {
				return access.Unclear
			}
			return access.Write
		},
		"COPY": func(w []string) access.Level {
			if slices.Contains(w, "PROGRAM") {
				return access.Unclear
			}
			return change("DELETE")(w) // of a query in parentheses
		},
		"LOAD": change("REPLACE"),
	}
}

// beyond are functions that a read-only transaction does not stop, because they
// act on the server rather than on data, read its files, or run SQL from a
// string. In PostgreSQL U&"..." can spell the name of any function.
var (
	beyondPostgres = regexp.MustCompile(`(?i)\bu&"|\b(?:pg_(?:terminate|cancel)_backend|pg_reload_conf|pg_rotate_logfile\w*|pg_promote|pg_switch_wal|pg_create_\w+|pg_drop_\w+|pg_copy_\w+|pg_(?:try_)?advisory_\w+|` +
		`pg_file_\w+|pg_read_\w+|pg_ls_\w+|pg_stat_file|pg_stat_reset\w*|pg_stat_statements_reset|pg_replication_\w+|pg_logical_\w+|pg_sync_replication_slots|pg_wal_replay_\w+|` +
		`pg_log_\w+|pg_(?:start|stop)_backup|pg_backup_\w+|pg_buffercache_\w+|lo_export|lo_import|dblink\w*|query_to_xml\w*|ts_stat|ts_rewrite|crosstab\w*|connectby)\b`)
	beyondMySQL = regexp.MustCompile(`(?i)\b(?:outfile|dumpfile|load_file|get_lock|sys_exec|sys_eval|group_replication_\w+|asynchronous_connection_failover_\w+)\b`)
)

func beyond(stmt string, mysql bool) bool {
	if mysql {
		return beyondMySQL.MatchString(stmt)
	}
	return beyondPostgres.MatchString(stmt)
}

// plain tells that the settings of a session make no difference to where the
// strings and names in a statement end.
func plain(stmt string) bool {
	return !strings.ContainsFunc(stmt, func(r rune) bool { return r == '\\' || r >= utf8.RuneSelf })
}

// quotedOption tells if EXPLAIN has an option in quotes, as in EXPLAIN
// ("analyze") DELETE, which PostgreSQL accepts and words leaves out.
func quotedOption(stmt string) bool {
	open, first := false, true
	for i := 0; i < len(stmt); {
		if n := skipQuoted(stmt, i, false); n > i {
			if open && stmt[i] == '"' {
				return true
			}
			i = n
			continue
		}
		start := i
		for i < len(stmt) && isWord(stmt[i]) {
			i++
		}
		switch w := strings.ToUpper(stmt[start:i]); {
		case w == "":
			if c := stmt[i]; c == ')' || c == '(' && open {
				return false
			} else if c == '(' {
				open = true
			}
			i++
		case !open && !first: // no options, or the old form without parentheses
			return false
		case open && known[w] != nil && w != "ANALYZE": // a query in parentheses
			return false
		default:
			first = false
		}
	}
	return false
}

// afterNumber finds what follows a number without a space, as in 1.5INTO.
var afterNumber = regexp.MustCompile(`^\d+(?:E\d+)?([^\d].*)$`)

// words returns the words of a statement in upper case, without quoted names,
// strings and comments. ok is false if there is something in it that MySQL runs
// although it looks like a comment.
func words(stmt string, mysql bool) (out []string, ok bool) {
	for i := 0; i < len(stmt); {
		if n := skipQuoted(stmt, i, mysql); n > i {
			if mysql && (strings.HasPrefix(stmt[i:], "/*!") || strings.HasPrefix(stmt[i:], "/*M!")) {
				return nil, false
			}
			i = n
			continue
		}
		if !isWord(stmt[i]) {
			i++
			continue
		}
		start := i
		for i < len(stmt) && isWord(stmt[i]) {
			i++
		}
		if !mysql && i == start+1 && i < len(stmt) && stmt[i] == '\'' && (stmt[start]|0x20) == 'e' {
			continue // the prefix of a string
		}
		w := strings.ToUpper(stmt[start:i])
		out = append(out, w)
		if m := afterNumber.FindStringSubmatch(w); m != nil {
			out = append(out, m[1])
		}
	}
	return out, true
}

// skipQuoted returns where the string, quoted name or comment at i ends, or i.
func skipQuoted(s string, i int, mysql bool) int {
	rest := s[i:]
	c := rest[0]
	until := func(from int, end string) int {
		if n := strings.Index(rest[min(from, len(rest)):], end); n >= 0 {
			return i + from + n + len(end)
		}
		return len(s)
	}
	switch {
	case strings.HasPrefix(rest, "--") && !mysql:
		if n := strings.IndexAny(rest, "\r\n"); n >= 0 {
			return i + n + 1
		}
		return len(s)
	case strings.HasPrefix(rest, "--") && (len(rest) == 2 || rest[2] <= ' ' || rest[2] == 0x7f), mysql && c == '#':
		return until(0, "\n")
	case strings.HasPrefix(rest, "/*") && mysql:
		return until(2, "*/")
	case strings.HasPrefix(rest, "/*"): // PostgreSQL nests comments
		for depth := 0; i < len(s); {
			switch {
			case strings.HasPrefix(s[i:], "/*"):
				depth++
				i += 2
			case strings.HasPrefix(s[i:], "*/"):
				i += 2
				if depth--; depth == 0 {
					return i
				}
			default:
				i++
			}
		}
		return len(s)
	case c == '\'' || c == '"' || mysql && c == '`':
		escapes := mysql && c != '`'
		if !mysql && c == '\'' && i > 0 && (s[i-1] == 'e' || s[i-1] == 'E') {
			escapes = i == 1 || !isWord(s[i-2])
		}
		for i++; i < len(s) && s[i] != c; i++ {
			if escapes && s[i] == '\\' {
				i++
			}
		}
		return min(i+1, len(s)) // a doubled quote just starts the next string
	case !mysql && c == '$' && (i == 0 || !isWord(s[i-1])):
		if tag := dollarTag.FindString(rest); tag != "" {
			return until(len(tag), tag)
		}
	}
	return i
}
