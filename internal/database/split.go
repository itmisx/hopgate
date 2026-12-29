package database

import (
	"regexp"
	"strings"
)

var (
	delimiterLine = regexp.MustCompile(`(?i)^delimiter[ \t]+(\S+)[^\n]*(?:\n|$)`)
	query         = regexp.MustCompile(`(?is)^(?:[\s(]|--[^\n]*\n|#[^\n]*\n|/\*.*?\*/)*(select|with|table|values|show)\b`)
	change        = regexp.MustCompile(`(?i)\b(?:insert|update|delete|merge)\b`)
	dollarTag     = regexp.MustCompile(`^\$(?:[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*)?\$`)
)

// split separates a script into statements like the mysql and psql clients do.
// Parts without anything but comments are left out.
func split(script string, mysql bool) []string {
	var out []string
	delim := ";"
	start, i := 0, 0
	content := false // anything but space and comments since start
	flush := func(end int) {
		if s := strings.TrimSpace(script[start:end]); content && s != "" {
			out = append(out, s)
		}
		content = false
	}
	for i < len(script) {
		rest := script[i:]
		c := rest[0]
		if mysql && !content && (c == 'd' || c == 'D') {
			if m := delimiterLine.FindStringSubmatch(rest); m != nil {
				delim = m[1]
				i += len(m[0])
				start = i
				continue
			}
		}
		switch {
		case strings.HasPrefix(rest, delim):
			flush(i)
			i += len(delim)
			start = i
		case skipQuoted(script, i, mysql) > i:
			comment := c == '-' || c == '#' || c == '/'
			hint := mysql && (strings.HasPrefix(rest, "/*!") || strings.HasPrefix(rest, "/*+"))
			content = content || !comment || hint
			i = skipQuoted(script, i, mysql)
		default:
			content = content || c > ' '
			i++
		}
	}
	flush(len(script))
	return out
}

// pageable tells whether a statement only reads, so that running it again for
// another page changes nothing. In case of doubt it says no.
func pageable(stmt string) bool {
	m := query.FindStringSubmatch(stmt)
	return m != nil && (!strings.EqualFold(m[1], "with") || !change.MatchString(stmt))
}

func isWord(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || '0' <= c && c <= '9' || 'a' <= c|0x20 && c|0x20 <= 'z'
}
