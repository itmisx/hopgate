package guard

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/itmisx/hopgate/internal/access"
)

func shown(s *screen) string {
	var out []string
	for i := range s.lines {
		saved := s.row
		s.row = -1 // everything is right of the cursor
		_, text := s.line(i)
		s.row = saved
		out = append(out, text)
	}
	return strings.TrimRight(strings.Join(out, "|"), "|")
}

func TestScreen(t *testing.T) {
	for in, want := range map[string]string{
		"ab\r\ncd":                             "ab|cd",
		"abc\b\b\x1b[K":                        "a",
		"abcd\x1b[3D\x1b[2P":                   "ad",
		"abcd\x1b[3D\x1b[2@xy":                 "axybcd",
		"0123456789ab":                         "0123456789ab|0123456789ab", // both rows are the same line
		"0123456789\r\r\nab":                   "0123456789ab|0123456789ab", // as busybox does it
		"\x1b]0;title\x07x\x1b(B\x1b[1;31my":   "xy",
		"中文字\b\b\x1b[K!":                       "中文!",
		"1\r\n2\r\n3\r\n4\r\n5":                "2|3|4|5",
		"a\x1b[?1049hvi\x1b[?1049lb":           "ab",
		"a\r\nb\x1b[2J\x1b[Hc":                 "c",
		"a\r\nb\r\nc\x1b[2;1H\x1b[Mx":          "a|x",
		"a\r\nb\x1b[1;1H\x1b[Lx":               "x|a|b",
		"\x1b[4;1Hx\x1b[A\x1b[Dy":              "||y|x",
		"ab\x1b[2Dcd\x1b7\x1b[3;3Hz\x1b8e":     "cde||",
		"\xe4\xb8":                             "",
		"x\x1b[999999999999999999999999Cy":     "x",
		"\x1b[?25l\x1b[>c\x1bPq\x1b\\x\x1b[2X": "x",
	} {
		s := newScreen(10, 4)
		for i := range len(in) { // split anywhere
			s.write([]byte{in[i]})
		}
		if got := shown(s); got != strings.TrimRight(want, "|") {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func FuzzScreen(f *testing.F) {
	f.Add([]byte("a\x1b[5;5H中\x1b[3L\x1b[2M\x1b[?47h\x1b[?47l\x1bM\t\x1b[9@\x1b[9P"), 3, 3)
	f.Fuzz(func(t *testing.T, b []byte, cols, rows int) {
		g := NewTerminal(cols%50, rows%50, access.Unclear)
		for i, c := range b {
			g.Output([]byte{c})
			if i%7 == 0 {
				g.Resize(int(c)%40, int(c)%13)
			}
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.scr.line(g.scr.row)
		g.onScreen()
	})
}

// shellTest is a real shell behind a guard.
type shellTest struct {
	t       *testing.T
	g       *Terminal
	pty     *os.File
	dir     string
	mu      sync.Mutex
	out     strings.Builder
	blocked []Blocked
}

const testPrompt = "me@host:~$ "

func startShell(t *testing.T, name string, deny access.Level) *shellTest {
	t.Helper()
	bin, err := exec.LookPath(name)
	if err != nil {
		t.Skip("no " + name)
	}
	dir := t.TempDir()
	args := map[string][]string{"bash": {"--norc", "--noprofile", "-i"}, "zsh": {"-f", "-i"}, "sh": {"-i"}}[name]
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TERM=xterm-256color", "PS1=" + testPrompt, "LANG=" + map[bool]string{true: "en_US.UTF-8", false: "C.UTF-8"}[runtime.GOOS == "darwin"], "HISTFILE=" + filepath.Join(dir, ".hist"), "BASH_SILENCE_DEPRECATION_WARNING=1"}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 60, Rows: 20})
	if err != nil {
		t.Fatal(err)
	}
	s := &shellTest{t: t, g: NewTerminal(60, 20, deny), pty: f, dir: dir}
	t.Cleanup(func() { f.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := f.Read(b)
			if n > 0 {
				s.g.Output(b[:n])
				s.mu.Lock()
				s.out.Write(b[:n])
				s.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	s.prompt()
	return s
}

func (s *shellTest) screen() string {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	return shown(s.g.scr)
}

// prompt waits until the shell is ready for the next command.
func (s *shellTest) prompt() {
	s.t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s.g.mu.Lock()
		before, _ := s.g.scr.line(s.g.scr.row)
		quiet := time.Since(s.g.last)
		s.g.mu.Unlock()
		if strings.TrimSpace(before) == strings.TrimSpace(testPrompt) && quiet > 30*time.Millisecond {
			return
		}
		if time.Now().After(end) {
			s.t.Fatalf("no prompt: %s", s.screen())
		}
	}
}

// types sends keys like the browser does. Each string is one message.
func (s *shellTest) types(keys ...string) {
	s.t.Helper()
	for _, k := range keys {
		if err := s.g.Input([]byte(k), func(b []byte) error { _, err := s.pty.Write(b); return err }, func(b Blocked) { s.blocked = append(s.blocked, b) }); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *shellTest) exists(name string) bool {
	_, err := os.Stat(filepath.Join(s.dir, name))
	return err == nil
}

func (s *shellTest) create(names ...string) {
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(s.dir, n), []byte("x"), 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
}

// stops checks that keys are stopped as command, and that keep still exists.
func (s *shellTest) stops(command, keep string, keys ...string) {
	s.t.Helper()
	s.blocked = nil
	s.create(keep)
	s.types(keys...)
	s.prompt()
	if len(s.blocked) != 1 || s.blocked[0].Command != command || !s.exists(keep) {
		s.t.Errorf("%q: %+v, still there %v\n%s", keys, s.blocked, s.exists(keep), s.screen())
	}
}

// A shell that misses the first Ctrl+C must not keep the command.
func TestCancelAgain(t *testing.T) {
	for _, misses := range []int{0, 1} {
		g, cancels := NewTerminal(80, 24, access.Delete), 0
		g.Output([]byte(testPrompt))
		begin := time.Now()
		if err := g.Input([]byte(" rm keep\r"), func(b []byte) error {
			if string(b) != "\x03" {
				g.Output(b) // the echo
				return nil
			}
			if cancels++; cancels > misses {
				g.Output([]byte("^C\r\n" + testPrompt))
			} else {
				g.Output([]byte("^C"))
			}
			return nil
		}, func(Blocked) { g.Output([]byte("\r\nblocked\r\n")) }); err != nil {
			t.Fatal(err)
		}
		if cancels != misses+1 {
			t.Errorf("%d missed, %d sent", misses, cancels)
		}
		if misses == 0 && time.Since(begin) > echoTime/2 {
			t.Error("waits for nothing")
		}
	}
}

func letters(s string) []string { return strings.Split(s, "") }

func TestShells(t *testing.T) {
	for _, name := range []string{"bash", "zsh", "sh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startShell(t, name, access.Delete)
			s.stops("rm keep", "keep", "rm keep\r")
			s.stops("rm keep", "keep", letters("rm keep\r")...)
			s.stops("rm 'ke 中文'", "ke 中文", "rm 'ke 中文'", "\r")
			s.stops("rm keep", "keep", "rxx", "\x7f", "\x7f", "m keep\r")
			s.stops("ls; rm keep", "keep", "ls; rm keep\recho again\r")
			long := "echo " + strings.Repeat("abcdefghi ", 14) + "; rm keep"
			s.stops(long, "keep", long+"\r")
			if name != "sh" { // never asks to be told
				s.stops("rm keep", "keep", "\x1b[I", "rm keep\r") // the window got the focus
			}

			// Allowed commands run.
			s.blocked = nil
			s.types("touch made; echo ok\r")
			s.prompt()
			if len(s.blocked) > 0 || !s.exists("made") || !strings.Contains(s.screen(), "|ok|") {
				t.Errorf("touch: %+v\n%s", s.blocked, s.screen())
			}
			// Over several lines.
			s.types("r\\\r")
			time.Sleep(100 * time.Millisecond)
			s.stops("r\\\nm keep", "keep", "m keep\r")
			s.types("echo 'a\r")
			time.Sleep(100 * time.Millisecond)
			s.types("b'\r")
			s.prompt()
			s.stops("rm keep", "keep", "rm keep\r")

			// Input that is not shown is a password, not a command.
			s.blocked = nil
			s.g.deny = 0 // for stty
			s.types("stty -echo; read x; stty echo; echo got-$x\r")
			s.g.deny = access.Delete
			time.Sleep(200 * time.Millisecond)
			s.types("secret rm\r")
			s.prompt()
			if len(s.blocked) > 0 || !strings.Contains(s.screen(), "got-secret rm") {
				t.Errorf("password: %+v\n%s", s.blocked, s.screen())
			}
			// Typed before the prompt is there.
			s.create("keep")
			s.types("sleep 0.3\r")
			s.types(letters("rm keep\r")...)
			time.Sleep(600 * time.Millisecond)
			if len(s.blocked) != 1 || !s.exists("keep") {
				t.Errorf("typed ahead: %+v", s.blocked)
			}
		})
	}
}

func TestEditing(t *testing.T) {
	for _, name := range []string{"bash", "zsh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startShell(t, name, access.Delete)
			if name == "zsh" {
				s.types("bindkey -e; RPROMPT=right; autoload compinit\r")
				s.prompt()
			}
			s.create("a-long-name")
			s.types("rm a-l", "\t")
			time.Sleep(100 * time.Millisecond)
			s.stops("rm a-long-name", "a-long-name", "\r")
			// Tab and Enter at once.
			s.stops("rm a-long-name", "a-long-name", "rm a-l", "\t", "\r")

			// Get a forbidden command into the history, as if from another time.
			s.g.deny = 0
			s.create("old")
			s.types("rm old\r")
			s.prompt()
			s.types("echo rm\r")
			s.prompt()
			s.g.deny = access.Delete
			s.stops("rm old", "old", "\x1b[A", "\x1b[A", "\r")
			s.stops("rm old", "old", "\x1b[A\x1b[A\r")
			s.stops("rm old", "old", "\x12", "m ol", "\r")
			s.blocked = nil
			s.types("\x1b[A", "\r") // echo rm
			s.prompt()
			if len(s.blocked) > 0 {
				t.Errorf("harmless one from the history: %+v", s.blocked)
			}

			// The cursor in the middle.
			s.stops("rm keep", "keep", "keep", "\x01", "rm ", "\r")
			s.stops("rm keep", "keep", "rm keep", "\x1b[D", "\x1b[D", "\r")
			if name == "bash" {
				s.stops("rm keep", "keep", "m keep", "\x1b[H", "r", "\r")
			}
			// Cut and paste within the line.
			s.stops("rm keep", "keep", "rm keep", "\x15", "\x19", "\r")
			// After clearing the screen.
			s.stops("rm keep", "keep", "rm k", "\x0c", "eep\r")
			// Pasted as a whole, with several lines.
			if name == "zsh" {
				s.stops("ls\nrm keep", "keep", "\x1b[200~ls\rrm keep\x1b[201~", "\r")
			}
			// Keys that would get around the check do nothing.
			s.blocked = nil
			s.create("keep")
			s.types("rm keep", "\x0f")
			time.Sleep(100 * time.Millisecond)
			if !s.exists("keep") {
				t.Error("Ctrl+O runs a command")
			}
			s.types("\x03")
			s.prompt()
		})
	}
}

func TestPager(t *testing.T) {
	if _, err := exec.LookPath("less"); err != nil {
		t.Skip("no less")
	}
	s := startShell(t, "bash", access.Unclear)
	s.create("keep")
	if err := os.WriteFile(filepath.Join(s.dir, "text"), []byte(strings.Repeat("line\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	s.types("less text\r")
	time.Sleep(300 * time.Millisecond)
	s.types("/line\r", "\r", "!rm keep\r")
	time.Sleep(200 * time.Millisecond)
	if len(s.blocked) != 1 || s.blocked[0].Command != "rm keep" || !s.exists("keep") {
		t.Errorf("%+v", s.blocked)
	}
	s.types("q")
	s.prompt()
	// Whoever may only look cannot run what is not known.
	s.stops("./x", "x", "./x\r")
	s.stops("echo a > b", "x", "echo a > b\r")
	s.blocked = nil
	s.types("ls -l | grep keep\r")
	s.prompt()
	if len(s.blocked) > 0 {
		t.Errorf("%+v", s.blocked)
	}
}
