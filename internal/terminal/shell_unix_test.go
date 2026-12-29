//go:build unix

package terminal

import (
	"bufio"
	"strings"
	"testing"
)

func TestResize(t *testing.T) {
	b, err := StartShell("sh")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Resize(123, 45); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("stty size; exit\n")); err != nil {
		t.Fatal(err)
	}
	for lines := bufio.NewScanner(b); lines.Scan(); {
		if strings.Contains(lines.Text(), "45 123") {
			return
		}
	}
	t.Fatal("the shell doesn't see the new size")
}

// Resizing while the terminal closes must not touch a released descriptor.
func TestResizeWhileClosing(t *testing.T) {
	for range 20 {
		b, err := StartShell("sh")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for b.Resize(100, 30) == nil {
			}
		}()
		b.Close()
		<-done
	}
}
