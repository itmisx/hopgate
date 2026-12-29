// Package guard recognizes what somebody is about to run in a terminal.
//
// This keeps people from mistakes, not attackers from their goal: scripts,
// aliases, programs with a command language of their own and much else hide
// what they do. The rights of the account on the machine are what counts.
package guard

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/itmisx/hopgate/internal/access"
)

// Classify tells what a command line does. Commands that are not known count as
// changes. open is set if the shell will wait for more, so that the line only
// makes sense together with the next one.
func Classify(line string) (does access.Level, open bool) {
	p := &parser{s: line}
	does = p.list(0)
	return does, p.open
}

const maxDepth = 8

type parser struct {
	s    string
	i    int
	open bool
}

// word is a part of a command. hidden means that only the shell knows it.
type word struct {
	text   string
	hidden bool
	quoted bool
}

// list reads commands up to end, or everything if end is 0.
func (p *parser) list(end byte) (does access.Level) {
	return p.nested(end, 0)
}

func (p *parser) nested(end byte, depth int) (does access.Level) {
	if depth > maxDepth {
		p.i = len(p.s)
		return access.Unclear
	}
	var cmd []word
	piped := false
	flush := func(pipe bool) {
		does |= command(cmd, piped, depth)
		cmd, piped = nil, pipe
	}
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case end != 0 && c == end:
			p.i++
			flush(false)
			return does
		case c == ' ' || c == '\t' || c == '\r':
			p.i++
		case c == '#' && (p.i == 0 || strings.ContainsRune(" \t\n;|&(", rune(p.s[p.i-1]))):
			for p.i < len(p.s) && p.s[p.i] != '\n' {
				p.i++
			}
		case c == ';' || c == '\n' || c == ')':
			p.i++
			flush(false)
		case c == '&' && strings.HasPrefix(p.s[p.i:], "&>"):
			p.i += 2
			does |= p.redirect(depth)
		case c == '&' || c == '|':
			p.i++
			pipe := c == '|'
			if p.i < len(p.s) && p.s[p.i] == c {
				p.i, pipe = p.i+1, false
			}
			flush(pipe)
			if c == '|' || !pipe && p.s[p.i-1] == '&' && p.i > 1 && p.s[p.i-2] == '&' {
				p.open = p.open || strings.TrimSpace(p.s[p.i:]) == ""
			}
		case c == '(':
			p.i++
			if len(cmd) > 0 && !strings.HasSuffix(cmd[len(cmd)-1].text, "=") {
				does |= access.Unclear // defines a function
			}
			does |= p.nested(')', depth+1)
		case c == '<':
			p.i++
			for p.i < len(p.s) && strings.IndexByte("<&-", p.s[p.i]) >= 0 {
				p.i++
			}
			if p.i < len(p.s) && p.s[p.i] == '(' {
				p.i++
				does |= p.nested(')', depth+1)
				cmd = append(cmd, word{text: "/dev/fd/63"})
				break
			}
			_, sub := p.word(depth)
			does |= sub
		case c == '>':
			p.i++
			does |= p.redirect(depth)
		default:
			w, sub := p.word(depth)
			does |= sub
			if p.i < len(p.s) && strings.IndexByte("<>", p.s[p.i]) >= 0 && !w.quoted && digits.MatchString(w.text) {
				break // the number of a file, not an argument
			}
			cmd = append(cmd, w)
		}
	}
	p.open = p.open || end != 0
	flush(false)
	return does
}

var digits = regexp.MustCompile(`^\d+$`)

// redirect is behind the first > of a redirection.
func (p *parser) redirect(depth int) access.Level {
	if p.i < len(p.s) && p.s[p.i] == '(' { // the input of another command
		p.i++
		return p.nested(')', depth+1)
	}
	for p.i < len(p.s) && strings.IndexByte(">|", p.s[p.i]) >= 0 {
		p.i++
	}
	dup := p.i < len(p.s) && p.s[p.i] == '&'
	if dup {
		p.i++
	}
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
	w, does := p.word(depth)
	switch {
	case dup && (w.text == "-" || digits.MatchString(strings.TrimSuffix(w.text, "-"))):
	case w.text == "/dev/null" || w.text == "/dev/stdout" || w.text == "/dev/stderr" || w.text == "/dev/tty":
	default:
		does |= access.Write
	}
	return does
}

// word reads one word and what the commands in it do.
func (p *parser) word(depth int) (w word, does access.Level) {
	var b strings.Builder
	// substitution is for $ and `, which also work within double quotes.
	substitution := func() {
		w.hidden = true
		rest := p.s[p.i:]
		switch {
		case rest[0] == '`':
			p.i++
			start := p.i
			for p.i < len(p.s) && p.s[p.i] != '`' {
				if p.s[p.i] == '\\' {
					p.i++
				}
				p.i++
			}
			if p.i >= len(p.s) {
				p.i, p.open = len(p.s), true
			}
			inner := &parser{s: strings.ReplaceAll(p.s[start:p.i], "\\`", "`")}
			does |= inner.nested(0, depth+1)
			p.i = min(p.i+1, len(p.s))
		case strings.HasPrefix(rest, "$(("):
			if n := strings.Index(rest, "))"); n >= 0 && !strings.ContainsAny(rest[3:n], "`$") {
				p.i += n + 2
				return
			}
			fallthrough
		case strings.HasPrefix(rest, "$("):
			p.i += 2
			does |= p.nested(')', depth+1)
		case strings.HasPrefix(rest, "${"):
			n := strings.IndexByte(rest, '}')
			if n < 0 {
				p.i, p.open = len(p.s), true
				return
			}
			if strings.ContainsAny(rest[2:n], "`$(") {
				does |= access.Unclear
			}
			p.i += n + 1
		default:
			p.i++
			for p.i < len(p.s) && (nameByte(p.s[p.i])) {
				p.i++
			}
		}
	}
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '\\':
			w.quoted = true
			p.i++
			if p.i >= len(p.s) {
				p.open = true
				w.text = b.String()
				return w, does
			}
			if p.s[p.i] != '\n' { // which continues the line
				b.WriteByte(p.s[p.i])
			}
			p.i++
		case c == '\'':
			w.quoted = true
			n := strings.IndexByte(p.s[p.i+1:], '\'')
			if n < 0 {
				b.WriteString(p.s[p.i+1:])
				p.i, p.open = len(p.s), true
				break
			}
			b.WriteString(p.s[p.i+1 : p.i+1+n])
			p.i += n + 2
		case c == '"':
			w.quoted = true
			for p.i++; p.i < len(p.s) && p.s[p.i] != '"'; {
				switch {
				case p.s[p.i] == '\\' && p.i+1 < len(p.s):
					if strings.IndexByte("$`\"\\\n", p.s[p.i+1]) < 0 {
						b.WriteByte('\\')
					}
					b.WriteByte(p.s[p.i+1])
					p.i += 2
				case p.s[p.i] == '`' || p.s[p.i] == '$' && p.i+1 < len(p.s) && p.s[p.i+1] != '"' && p.s[p.i+1] != ' ':
					substitution()
				default:
					b.WriteByte(p.s[p.i])
					p.i++
				}
			}
			if p.i >= len(p.s) {
				p.open = true
			}
			p.i = min(p.i+1, len(p.s))
		case c == '$' && p.i+1 < len(p.s) && p.s[p.i+1] == '\'': // with escapes like \x72
			end := strings.IndexByte(p.s[p.i+2:], '\'')
			w.quoted = true
			if end < 0 {
				p.i, p.open = len(p.s), true
				break
			}
			text := p.s[p.i+2 : p.i+2+end]
			w.hidden = w.hidden || strings.Contains(text, "\\")
			b.WriteString(text)
			p.i += end + 3
		case c == '$' || c == '`':
			substitution()
		case strings.IndexByte(" \t\r\n;&|()<>", c) >= 0:
			w.text = b.String()
			return w, does
		default:
			b.WriteByte(c)
			p.i++
		}
	}
	w.text = b.String()
	return w, does
}

func nameByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c|0x20 && c|0x20 <= 'z'
}

var (
	assignment = regexp.MustCompile(`^[A-Za-z_]\w*(\[[^\]]*\])?\+?=`)
	// before are words that a command may follow.
	before = strings.Fields("if then else elif while until do time ! { coproc")
	// closing are words of the shell that end something.
	closing = strings.Fields("fi done esac } ]]")
	shells  = strings.Fields("sh bash zsh dash ash ksh mksh fish csh tcsh rbash")
)

// command judges one command. piped is set if it reads the output of another.
func command(words []word, piped bool, depth int) access.Level {
	for len(words) > 0 && !words[0].quoted && (slices.Contains(before, words[0].text) || assignment.MatchString(words[0].text)) {
		words = words[1:]
	}
	if len(words) == 0 {
		return access.Read
	}
	w := words[0]
	if w.hidden || strings.ContainsAny(w.text, "*?[]{}") && w.text != "[" && w.text != "[[" && w.text != "}" && w.text != "]]" {
		return access.Unclear // the name of the command itself
	}
	if strings.HasPrefix(w.text, "!") && !w.quoted {
		return access.Unclear // something from the history
	}
	name := path.Base(w.text)
	args := words[1:]
	if slices.Contains(closing, name) {
		return access.Read
	}
	if last := words[len(words)-1]; piped && slices.Contains(shells, path.Base(last.text)) {
		return access.Unclear // runs what the other command writes, perhaps with sudo
	}
	if slices.Contains(shells, name) {
		return shell(args, depth)
	}
	if f := rules[name]; f != nil {
		return f(args, depth)
	}
	if strings.HasPrefix(name, "mkfs") {
		return access.Unclear
	}
	if len(args) == 1 && (args[0].text == "--version" || args[0].text == "--help") {
		return access.Read
	}
	return access.Write
}

// run judges a command line given as a text, like that of sh -c.
func run(text string, depth int) access.Level {
	p := &parser{s: text}
	return p.nested(0, depth+1)
}

func shell(args []word, depth int) access.Level {
	for i, a := range args {
		if strings.HasPrefix(a.text, "-") && !strings.HasPrefix(a.text, "--") && strings.Contains(a.text, "c") {
			if i+1 == len(args) || args[i+1].hidden {
				return access.Unclear
			}
			return run(args[i+1].text, depth)
		}
		if a.text == "-s" { // reads commands from elsewhere
			return access.Unclear
		}
		if a.text == "--version" || a.text == "--help" {
			return access.Read
		}
		if !strings.HasPrefix(a.text, "-") {
			return access.Write // a script
		}
	}
	return access.Write // another shell, whose lines are seen as well
}
