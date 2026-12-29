package guard

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// screen follows what a terminal shows, as far as it takes to read the line
// that is being edited. Colours and the like are ignored.
type screen struct {
	cols, rows int
	lines      []row
	row, col   int
	savedRow   int
	savedCol   int
	alt        bool // a program has the whole screen for itself
	main       []row
	mainRow    int
	mainCol    int
	full       bool // the cursor was at the right margin before the last \r

	state byte // see write
	seq   []byte
	tail  []byte // of an unfinished character
}

// row is a line of the screen. Cells are 0 where nothing was ever written, and
// wide where the character before takes up two.
type row struct {
	cells   []rune
	wrapped bool // continues the one before
}

const (
	wide = -1

	ground, escape, csi, text, textEscape, charset = 0, 1, 2, 3, 4, 5
)

func newScreen(cols, rows int) *screen {
	s := &screen{}
	s.resize(cols, rows)
	return s
}

func (s *screen) resize(cols, rows int) {
	cols, rows = max(cols, 2), max(rows, 2)
	if drop := s.row - rows + 1; drop > 0 { // what is at the cursor stays
		s.lines = s.lines[drop:]
		s.row -= drop
	}
	s.cols, s.rows = cols, rows
	for len(s.lines) < rows {
		s.lines = append(s.lines, row{})
	}
	s.lines = s.lines[:rows]
	s.col = min(s.col, cols)
}

func (s *screen) write(p []byte) {
	if len(s.tail) > 0 {
		p = append(s.tail, p...)
		s.tail = nil
	}
	for len(p) > 0 {
		c := p[0]
		if s.state != ground {
			p = p[1:]
			s.sequence(c)
			continue
		}
		switch {
		case c >= 0x80:
			if !utf8.FullRune(p) {
				s.tail = append([]byte(nil), p...)
				return
			}
			r, n := utf8.DecodeRune(p)
			p = p[n:]
			s.put(r)
			continue
		case c >= ' ' && c != 0x7f:
			s.put(rune(c))
		default:
			s.control(c)
		}
		p = p[1:]
	}
}

func (s *screen) control(c byte) {
	switch c {
	case '\r':
		s.full = s.full || s.col >= s.cols // it sends more than one
		s.col = 0
		return
	case '\n', '\v', '\f':
		// The shell of busybox goes to the next row by itself at the margin.
		full := s.col >= s.cols || s.col == 0 && s.full
		s.down()
		if full {
			s.lines[s.row].wrapped = true
		}
	case '\b':
		s.col = max(min(s.col, s.cols-1)-1, 0)
	case '\t':
		s.col = min((s.col/8+1)*8, s.cols-1)
	case 0x1b:
		s.state, s.seq = escape, s.seq[:0]
	}
	s.full = false
}

func (s *screen) down() {
	if s.row < s.rows-1 {
		s.row++
		return
	}
	s.lines = append(s.lines[1:], row{})
}

func (s *screen) put(r rune) {
	w := width(r)
	if w == 0 {
		return
	}
	if s.col+w > s.cols {
		s.col = 0
		s.down()
		s.lines[s.row].wrapped = true
	}
	l := &s.lines[s.row]
	l.reach(s.col + w)
	l.cells[s.col] = r
	if w == 2 {
		l.cells[s.col+1] = wide
	}
	s.col += w
	s.full = false
}

func (l *row) reach(n int) {
	for len(l.cells) < n {
		l.cells = append(l.cells, 0)
	}
}

func (l *row) erase(from, to int) {
	if to >= len(l.cells) {
		l.cells = l.cells[:min(from, len(l.cells))]
		return
	}
	for i := from; i < to; i++ {
		l.cells[i] = 0
	}
}

// sequence reads the rest of an escape sequence.
func (s *screen) sequence(c byte) {
	switch s.state {
	case escape:
		s.state = ground
		switch c {
		case '[':
			s.state = csi
		case ']', 'P', 'X', '^', '_':
			s.state = text
		case '(', ')', '*', '+', '#', '%', ' ':
			s.state = charset
		case '7':
			s.savedRow, s.savedCol = s.row, s.col
		case '8':
			s.row, s.col = min(s.savedRow, s.rows-1), min(s.savedCol, s.cols)
		case 'D':
			s.down()
		case 'E':
			s.col = 0
			s.down()
		case 'M':
			s.up()
		case 'c':
			*s = *newScreen(s.cols, s.rows)
		}
	case charset:
		s.state = ground
	case text:
		if c == 7 {
			s.state = ground
		} else if c == 0x1b {
			s.state = textEscape
		}
	case textEscape:
		s.state = text
		if c == '\\' {
			s.state = ground
		}
	case csi:
		switch {
		case c >= 0x40 && c <= 0x7e:
			s.state = ground
			s.run(c, string(s.seq))
		case c == 0x1b:
			s.state, s.seq = escape, s.seq[:0]
		case c < ' ':
			s.control(c)
		case len(s.seq) < 256:
			s.seq = append(s.seq, c)
		}
	}
}

func (s *screen) up() {
	if s.row > 0 {
		s.row--
		return
	}
	copy(s.lines[1:], s.lines[:len(s.lines)-1])
	s.lines[0] = row{}
}

func (s *screen) run(c byte, seq string) {
	if strings.HasPrefix(seq, "?") {
		for _, mode := range strings.Split(seq[1:], ";") {
			if mode == "1049" || mode == "1047" || mode == "47" {
				s.alternate(c)
			}
		}
		return
	}
	if strings.ContainsAny(seq, "<=> !\"$'") {
		return
	}
	args := strings.Split(seq, ";")
	arg := func(i, missing int) int {
		if i < len(args) {
			if n, err := strconv.Atoi(args[i]); err == nil && n > 0 {
				return min(n, 10000)
			}
		}
		return missing
	}
	n := arg(0, 1)
	at := min(s.col, s.cols-1)
	l := &s.lines[s.row]
	switch c {
	case 'A':
		s.row = max(s.row-n, 0)
	case 'B', 'e':
		s.row = min(s.row+n, s.rows-1)
	case 'C', 'a':
		s.col = min(at+n, s.cols-1)
	case 'D':
		s.col = max(at-n, 0)
	case 'E':
		s.row, s.col = min(s.row+n, s.rows-1), 0
	case 'F':
		s.row, s.col = max(s.row-n, 0), 0
	case 'G', '`':
		s.col = min(n, s.cols) - 1
	case 'd':
		s.row = min(n, s.rows) - 1
	case 'H', 'f':
		s.row, s.col = min(n, s.rows)-1, min(arg(1, 1), s.cols)-1
	case 'K':
		switch arg(0, 0) {
		case 0:
			l.erase(at, s.cols)
		case 1:
			l.erase(0, at+1)
		case 2:
			l.erase(0, s.cols)
		}
	case 'J':
		from, to := s.row+1, s.rows
		switch arg(0, 0) {
		case 0:
			l.erase(at, s.cols)
		case 1:
			from, to = 0, s.row
			l.erase(0, at+1)
		case 2:
			from = 0
		default:
			return
		}
		for i := from; i < to; i++ {
			s.lines[i] = row{}
		}
	case 'P':
		if at < len(l.cells) {
			l.cells = append(l.cells[:at], l.cells[min(at+n, len(l.cells)):]...)
		}
	case 'X':
		l.erase(at, min(at+n, s.cols))
	case '@':
		if at < len(l.cells) {
			moved := append(make([]rune, min(n, s.cols)), l.cells[at:]...)
			l.cells = append(l.cells[:at], moved...)
			l.cells = l.cells[:min(len(l.cells), s.cols)]
		}
	case 'L', 'M':
		rest := s.lines[s.row:]
		n = min(n, len(rest))
		if c == 'L' {
			copy(rest[n:], rest)
			clear(rest[:n])
		} else {
			copy(rest, rest[n:])
			clear(rest[len(rest)-n:])
		}
	case 'S':
		for range min(n, s.rows) {
			s.lines = append(s.lines[1:], row{})
		}
	case 's':
		s.savedRow, s.savedCol = s.row, s.col
	case 'u':
		s.row, s.col = min(s.savedRow, s.rows-1), min(s.savedCol, s.cols)
	}
}

func (s *screen) alternate(c byte) {
	switch {
	case c == 'h' && !s.alt:
		s.alt, s.main, s.mainRow, s.mainCol = true, s.lines, s.row, s.col
		s.lines = make([]row, s.rows)
	case c == 'l' && s.alt:
		s.alt, s.lines, s.row, s.col = false, s.main, s.mainRow, s.mainCol
		s.main = nil
		s.resize(s.cols, s.rows)
	}
}

// line returns the line that the cursor is in, from row start on, which may
// take up several rows of the screen. before is what is left of the cursor.
func (s *screen) line(at int) (before, after string) {
	first, last := at, at
	for first > 0 && s.lines[first].wrapped {
		first--
	}
	for last+1 < s.rows && s.lines[last+1].wrapped {
		last++
	}
	var b, a strings.Builder
	for i := first; i <= last; i++ {
		for j, r := range s.lines[i].cells {
			if i > s.row || i == s.row && j >= s.col {
				if r == 0 { // what follows is a prompt on the right
					return b.String(), a.String()
				}
				if r != wide {
					a.WriteRune(r)
				}
				continue
			}
			if r == 0 {
				r = ' '
			}
			if r != wide {
				b.WriteRune(r)
			}
		}
		if i == s.row {
			for j := len(s.lines[i].cells); j < s.col && last == i; j++ {
				b.WriteByte(' ')
			}
		}
	}
	return b.String(), a.String()
}

// width is how many cells a character takes up.
func width(r rune) int {
	switch {
	case r >= 0x300 && r <= 0x36f, r >= 0x200b && r <= 0x200f, r >= 0xfe00 && r <= 0xfe0f, r == 0xfeff, r >= 0x20d0 && r <= 0x20ff:
		return 0
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf && r != 0x303f, r >= 0xac00 && r <= 0xd7a3, r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f, r >= 0xff00 && r <= 0xff60, r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1f64f, r >= 0x1f900 && r <= 0x1f9ff,
		r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}
