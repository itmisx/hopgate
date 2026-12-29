//go:build unix

package terminal

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type shell struct {
	*os.File // the pty
	cmd      *exec.Cmd
	exited   chan struct{}
	close    sync.Once
}

// StartShell runs a login shell on this machine as the current user.
func StartShell(command string) (Backend, error) {
	path, err := findShell(command)
	if err != nil {
		return nil, err
	}
	// A fresh environment, so that secrets passed to our own process don't
	// leak into the user's shell. The login profile fills in the rest.
	env := []string{"TERM=xterm-256color", "SHELL=" + path}
	for _, k := range []string{"PATH", "TZ", "LANG", "LC_ALL", "LC_CTYPE"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	if os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" {
		// Services usually start without a locale, which garbles non-ASCII input.
		env = append(env, "LANG="+map[bool]string{true: "en_US.UTF-8", false: "C.UTF-8"}[runtime.GOOS == "darwin"])
	}
	cmd := exec.Command(path)
	cmd.Args[0] = "-" + filepath.Base(path) // convention for a login shell
	if u, err := user.Current(); err == nil {
		env = append(env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
		if st, err := os.Stat(u.HomeDir); err == nil && st.IsDir() {
			cmd.Dir = u.HomeDir
		}
	}
	cmd.Env = env
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		return nil, fmt.Errorf("start shell: %w", err)
	}
	s := &shell{File: f, cmd: cmd, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(s.exited)
	}()
	return s, nil
}

func findShell(command string) (string, error) {
	if command != "" {
		return exec.LookPath(command)
	}
	for _, c := range []string{os.Getenv("SHELL"), "bash", "sh"} {
		if c == "" {
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no shell found")
}

func (s *shell) Resize(cols, rows int) error {
	// Unlike pty.Setsize, this can't hit a descriptor that Close has released.
	c, err := s.File.SyscallConn()
	if err != nil {
		return err
	}
	if e := c.Control(func(fd uintptr) {
		err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
	}); e != nil {
		return e
	}
	return err
}

func (s *shell) Wait() int {
	<-s.exited
	return s.cmd.ProcessState.ExitCode()
}

// Close hangs up like a closed terminal window would. Jobs started with nohup
// survive, the shell itself does not.
func (s *shell) Close() error {
	s.close.Do(func() {
		select {
		case <-s.exited:
		default:
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGHUP)
			go func() {
				select {
				case <-s.exited:
				case <-time.After(3 * time.Second):
					_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
				}
			}()
		}
		_ = s.File.Close()
	})
	return nil
}
