package database

import "strings"

// unconditional returns UPDATE or DELETE if the statement does that to all rows
// because it has no WHERE of its own, and otherwise nothing. The condition of a
// subquery doesn't count. What the code of functions and procedures does is not
// looked at.
func unconditional(stmt string, mysql bool) string {
	type level struct {
		verb  string // UPDATE or DELETE that still needs a condition
		words int
	}
	levels := []level{{}}
	first, prev := "", ""         // the statement's first word, and the token before
	explain, plain := false, true // plain: doesn't run the statement
	for i := 0; i < len(stmt); {
		if n := skipQuoted(stmt, i, mysql); n > i {
			if c := stmt[i]; c == '\'' || c == '"' || c == '`' || c == '$' {
				prev = "'"
				levels[len(levels)-1].words++
			}
			i = n
			continue
		}
		top := &levels[len(levels)-1]
		c := stmt[i]
		if !isWord(c) {
			switch {
			case c == '(':
				levels = append(levels, level{})
			case c == ')' && len(levels) > 1:
				if top.verb != "" {
					return top.verb
				}
				levels = levels[:len(levels)-1]
			}
			if c > ' ' {
				prev = string(c)
			}
			i++
			continue
		}
		start := i
		for i < len(stmt) && isWord(stmt[i]) {
			i++
		}
		w := strings.ToUpper(stmt[start:i])
		if first == "" {
			first, explain = w, w == "EXPLAIN" || w == "DESCRIBE" || w == "DESC"
			plain = mysql || !explain || !quotedOption(stmt)
			if !explain && known[w] == nil || w == "CREATE" {
				return "" // code that is run later or elsewhere
			}
		}
		top.words++
		switch w {
		case "ANALYZE", "ANALYSE":
			plain = false
		case "WHERE":
			if prev != "." {
				top.verb = ""
			}
		case "UPDATE", "DELETE":
			begins := top.words == 1
			if len(levels) == 1 && !begins {
				switch {
				case first == "WITH":
					begins = prev == ")"
				case explain, mysql && first == "ANALYZE":
					begins = prev != "FOR" && prev != "KEY" && prev != "."
				}
			}
			// In parentheses it is a statement only if something follows.
			if begins && (len(levels) == 1 || strings.TrimSpace(stmt[i:]) != "" && !strings.ContainsAny(strings.TrimSpace(stmt[i:])[:1], "),.=")) {
				top.verb = w
			}
		}
		prev = w
	}
	if explain && plain {
		return ""
	}
	return levels[0].verb
}
