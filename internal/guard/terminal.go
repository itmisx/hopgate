package guard

import (
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/itmisx/hopgate/internal/access"
)

const (
	// echoTime is how long to wait for what was typed to show up. Passwords
	// never do.
	echoTime = time.Second
	// quietTime without output means that the shell is done with a key.
	quietTime = 60 * time.Millisecond
	// maxLine is how much of a command is looked at. Longer ones are refused.
	maxLine = 64 << 10
)

// Terminal stands between a user and a shell, and checks every line before the
// Enter that runs it gets through.
type Terminal struct {
	deny access.Level

	typing sync.Mutex // held by Input, which lets go of mu while it waits

	mu      sync.Mutex
	scr     *screen
	changed chan struct{} // closed and replaced with every output
	outputs int
	last    time.Time // of the last output

	line    line
	pending string // the lines before of a command that is not complete yet
	prompt  string // of the first of them
	paste   bool
	keys    []byte // an unfinished escape sequence
}

// line is what the user has done since the last Enter.
type line struct {
	begun  bool
	prompt string // what was left of the cursor before

	typed string
	// edited is set by keys whose effect only the shell knows, like Tab.
	edited  bool
	outputs int // Terminal.outputs before the last of them
	// inside is set if the cursor may not be at the end.
	inside bool
}

// Blocked is a command that was stopped.
type Blocked struct {
	Command string // empty if it was not shown on the screen
	Does    access.Level
}

// NewTerminal returns a guard for somebody who must not do what is in deny.
func NewTerminal(cols, rows int, deny access.Level) *Terminal {
	return &Terminal{deny: deny, scr: newScreen(cols, rows), changed: make(chan struct{})}
}

func (t *Terminal) Resize(cols, rows int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.scr.resize(cols, rows)
}

// Output has to be told everything that the user gets to see.
func (t *Terminal) Output(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.scr.write(p)
	t.outputs++
	t.last = time.Now()
	close(t.changed)
	t.changed = make(chan struct{})
}

// Input passes what the user types on to send. A command that is not allowed
// is cancelled instead, and what came with it is dropped.
func (t *Terminal) Input(p []byte, send func([]byte) error, blocked func(Blocked)) error {
	t.typing.Lock()
	defer t.typing.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.keys) > 0 {
		p = append(t.keys, p...)
		t.keys = nil
	}
	start, i := 0, 0
	flush := func() error {
		part := p[start:i]
		start = i
		if len(part) == 0 {
			return nil
		}
		t.mu.Unlock()
		defer t.mu.Lock()
		return send(part)
	}
	for i < len(p) {
		c := p[i]
		enter := (c == '\r' || c == '\n') && !t.paste
		if !enter && !t.line.begun {
			before, _ := t.scr.line(t.scr.row)
			t.line.begun, t.line.prompt = true, before
			if t.pending != "" && before == t.prompt {
				t.pending = "" // the shell has started over
			}
		}
		switch {
		case enter:
			if err := flush(); err != nil {
				return err
			}
			if b := t.check(); b != nil {
				t.line, t.pending = line{}, ""
				return t.cancel(*b, send, blocked)
			}
			t.line = line{}
			i++
		case c == 0x1b:
			n := t.escape(p[i:])
			if n == 0 { // the rest is still to come
				if err := flush(); err != nil {
					return err
				}
				t.keys = append([]byte(nil), p[i:]...)
				return nil
			}
			i += n
		case c == 0x0f || c == 0x18:
			// Would run a line and fetch another one, or open an editor to do so.
			if err := flush(); err != nil {
				return err
			}
			i++
			start = i
		default:
			t.key(c)
			i++
		}
	}
	return flush()
}

// cancel gives up the line on the screen. Once in a while, bash shows ^C but
// keeps the line, and would run the rest of it with the next Enter. The keys
// that follow have to wait until it is gone.
func (t *Terminal) cancel(b Blocked, send func([]byte) error, blocked func(Blocked)) error {
	before, after := t.scr.line(t.scr.row)
	old := strings.TrimSpace(before + after)
	t.mu.Unlock()
	blocked(b)
	err := send([]byte{3})
	t.mu.Lock()
	if err != nil || b.Command == "" || t.scr.alt || old == "" {
		return err
	}
	if t.await(echoTime, func() (bool, time.Duration) {
		before, after := t.scr.line(t.scr.row)
		now := before + after // empty until there is a prompt, if blocked has shown something
		return strings.TrimSpace(now) != "" && !strings.HasPrefix(now, old) && !strings.Contains(now, "^C"), 0
	}) {
		return nil
	}
	t.mu.Unlock()
	defer t.mu.Lock()
	return send([]byte{3})
}

func (t *Terminal) key(c byte) {
	l := &t.line
	switch {
	case c >= ' ' && c != 0x7f, t.paste && (c == '\r' || c == '\n' || c == '\t'):
		if c == '\r' {
			c = '\n'
		}
		if len(l.typed) <= maxLine {
			l.typed += string([]byte{c})
		}
	case c == 0x7f || c == '\b':
		_, n := utf8.DecodeLastRuneInString(l.typed)
		l.typed = l.typed[:len(l.typed)-n]
		if l.edited {
			l.outputs = t.outputs
		}
	case c == 3, c == 0x1a, c == 0x1c: // cancelled
		*l = line{}
		t.pending = ""
	default:
		l.edited, l.outputs = true, t.outputs
		// Tab, End, Ctrl+E, K, L, N, P, U, W and Y leave the cursor at the end.
		l.inside = l.inside || strings.IndexByte("\t\x05\x0b\x0c\x0e\x10\x15\x17\x19", c) < 0
	}
}

// escape reads a key that sends several bytes and returns their number, or 0 if
// some are missing.
func (t *Terminal) escape(p []byte) int {
	l := &t.line
	edited := func(inside bool) {
		l.edited, l.outputs, l.inside = true, t.outputs, l.inside || inside
	}
	if len(p) == 1 { // the key itself
		edited(true)
		return 1
	}
	switch p[1] {
	case '[':
		for i, c := range p[2:] {
			if c < 0x40 || c > 0x7e {
				continue
			}
			switch seq := string(p[2 : 2+i]); {
			case c == '~' && seq == "200":
				t.paste = true
			case c == '~' && seq == "201":
				t.paste = false
			case strings.IndexByte("cRnIOutyx", c) >= 0 && c != 'u' && c != 'x', c == 'M' || c == 'm':
				// Answers of the terminal itself, focus, and the mouse.
			default:
				edited(strings.IndexByte("ABCF", c) < 0 && !(c == '~' && (seq == "4" || seq == "8")))
			}
			return 3 + i
		}
		if len(p) > 64 {
			return len(p)
		}
		return 0
	case 'O':
		if len(p) < 3 {
			return 0
		}
		edited(strings.IndexByte("ABCF", p[2]) < 0)
		return 3
	case ']', 'P': // answers of the terminal
		for i := 2; i < len(p); i++ {
			if p[i] == 7 {
				return i + 1
			}
			if p[i] == 0x1b && i+1 < len(p) {
				return i + 2
			}
		}
		if len(p) > 4096 {
			return len(p)
		}
		return 0
	}
	edited(true)
	return 2
}

// await waits for output until ok or the time is up.
func (t *Terminal) await(limit time.Duration, ok func() (done bool, again time.Duration)) bool {
	end := time.Now().Add(limit)
	for {
		done, again := ok()
		if done {
			return true
		}
		left := time.Until(end)
		if left <= 0 {
			return false
		}
		if again > 0 {
			left = min(left, again)
		}
		changed := t.changed
		t.mu.Unlock()
		timer := time.NewTimer(left)
		select {
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		t.mu.Lock()
	}
}

var (
	// shellEscape is how pagers and editors run commands.
	shellEscape = regexp.MustCompile(`!(.*)$`)
	// search is what bash shows instead of the prompt while it looks for a command.
	search = regexp.MustCompile("^\\([^)]*i-search\\)`[^']*': ")
	// anyPrompt guesses where a prompt ends if we missed its start.
	anyPrompt = regexp.MustCompile(`^.*?[$#%>❯➜λ»](?: |$)`)
	masked    = regexp.MustCompile(`^[*•●]+$`)
)

// check returns the command that Enter would run if it is not allowed.
func (t *Terminal) check() *Blocked {
	l := &t.line
	if t.scr.alt {
		if m := shellEscape.FindStringSubmatch(l.typed); m != nil && m[1] != "" {
			if does, _ := Classify(m[1]); does&t.deny != 0 {
				return &Blocked{m[1], does}
			}
		}
		return nil
	}
	if !l.begun {
		return nil // just Enter
	}
	var command string
	if !l.edited {
		if strings.TrimSpace(l.typed) == "" {
			return nil
		}
		// Only the last line of a paste is where the cursor is.
		shown := l.typed[strings.LastIndexByte(l.typed, '\n')+1:]
		if n := len(shown) - 400; n > 0 {
			shown = strings.ToValidUTF8(shown[n:], "")
		}
		if t.await(echoTime, func() (bool, time.Duration) {
			before, _ := t.scr.line(t.scr.row)
			return strings.HasSuffix(before, shown), 0
		}) {
			command = l.typed
		} else if command = t.onScreen(); strings.TrimSpace(command) == "" || masked.MatchString(strings.TrimSpace(command)) {
			// A password, most likely. It must not end up in a log. Commands are
			// recognized nevertheless, as the shell can be told not to show them.
			if does, _ := Classify(l.typed); does&t.deny != 0 && isCommand(l.typed) {
				return &Blocked{"", does}
			}
			return nil
		}
	} else {
		t.await(echoTime, func() (bool, time.Duration) {
			quiet := time.Since(t.last)
			return t.outputs > l.outputs && quiet >= quietTime, max(quietTime-quiet, 0)
		})
		command = t.onScreen()
	}
	full := t.pending + command
	does, open := Classify(full)
	if len(full) > maxLine {
		does = access.Unclear
	}
	if does&t.deny != 0 {
		return &Blocked{strings.TrimSpace(full), does}
	}
	if !open {
		t.pending = ""
	} else {
		if t.pending == "" {
			t.prompt = l.prompt
		}
		t.pending = full + "\n"
	}
	return nil
}

func isCommand(s string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(s), " ")
	return rules[path.Base(name)] != nil
}

// onScreen reads the command that is being edited from the screen.
func (t *Terminal) onScreen() string {
	l := &t.line
	before, after := t.scr.line(t.scr.row)
	if l.inside {
		before += after
	}
	if m := search.FindString(before); m != "" {
		return before[len(m):]
	}
	if rest, ok := strings.CutPrefix(before, l.prompt); ok && strings.TrimSpace(l.prompt) != "" {
		return rest
	}
	// A command from the history may have several lines.
	if strings.TrimSpace(l.prompt) != "" {
		text := before
		for i := t.scr.row; i > 0 && i > t.scr.row-50; {
			for i > 0 && t.scr.lines[i].wrapped {
				i--
			}
			if i--; i < 0 {
				break
			}
			above, right := t.scr.line(i)
			if rest, ok := strings.CutPrefix(above+right, l.prompt); ok {
				return rest + "\n" + text
			}
			text = above + right + "\n" + text
		}
	}
	return before[len(anyPrompt.FindString(before)):]
}
