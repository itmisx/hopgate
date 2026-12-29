package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/config"
)

func TestRecordingsCleanUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r, err := openRecordings(dir, 30, 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	add := func(daysAgo, size int, exts ...string) string {
		id := time.Now().AddDate(0, 0, -daysAgo).UTC().Format(recordingTime) + "-" + newID()
		for _, ext := range exts {
			if err := os.WriteFile(r.path(id, ext), make([]byte, size), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	expect := func(what string, want ...string) {
		t.Helper()
		r.cleanUp()
		files, _ := os.ReadDir(r.dir)
		var got []string
		for _, f := range files {
			if id, _, _ := strings.Cut(f.Name(), "."); !slices.Contains(got, id) {
				got = append(got, id)
			}
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: kept %q, want %q", what, got, want)
		}
	}

	add(40, 10, ".cast", ".json")
	add(41, 10, ".cast")                      // a crash before the description was written
	add(42, 0, ".cast", ".json", ".json.tmp") // and while it was
	live := add(43, 100, ".cast", ".json")
	r.setLive(live, true)
	a, b, c := add(3, 100, ".cast"), add(2, 100, ".cast"), add(1, 100, ".cast", ".json")
	os.WriteFile(filepath.Join(r.dir, "notes"), nil, 0o600)
	expect("by age", live, a, b, c, "notes")

	// 600 bytes are there. A twentieth of the limit is kept free.
	r.maxTotal = 600
	expect("by size", live, b, c, "notes")
	expect("again", live, b, c, "notes")
	r.maxTotal = 1
	expect("live ones stay", live, "notes")
	r.setLive(live, false)
	r.keepDays, r.maxTotal = -1, -1<<30
	expect("no limits", live, "notes")
}

// Writing a lot makes room without waiting for the next hour.
func TestRecordingsMakeRoom(t *testing.T) {
	t.Parallel()
	r, err := openRecordings(t.TempDir(), 30, 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r.maxTotal, r.maxOne = 100_000, 20_000
	for range 10 {
		rec, err := r.start(recordingInfo{User: "u"}, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		for err == nil {
			err = rec.output([]byte(strings.Repeat("x", 1000)))
		}
		if !errors.Is(err, errRecordingFull) || !errors.Is(rec.output([]byte("x")), errRecordingFull) {
			t.Fatal(err)
		}
		// While it is live: it may be removed then, being as old as the others.
		if fi, err := os.Stat(r.path(rec.info.ID, ".cast")); err != nil || fi.Size() > r.maxOne {
			t.Fatalf("%v %v", fi, err)
		}
		rec.close()
	}
	waitFor(t, func() bool {
		var total int64
		files, _ := os.ReadDir(r.dir)
		for _, f := range files {
			if fi, err := f.Info(); err == nil {
				total += fi.Size()
			}
		}
		return total <= r.maxTotal
	})
}

func TestRecordingLimitEndsSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	e.handler.Load().recordings.maxOne = 200_000
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := e.term(ctx, "local")
	c.SetReadLimit(1 << 20)
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":80,"rows":24}`))
	c.Write(ctx, websocket.MessageBinary, []byte("yes recorded\n"))
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("no reason given: %v", err)
		}
		var m termMsg
		if typ == websocket.MessageText && json.Unmarshal(b, &m) == nil && m.Type == "exit" {
			if m.Message != errRecordingFull.Error() {
				t.Errorf("message %q", m.Message)
			}
			break
		}
	}
	waitFor(t, func() bool { l, _ := e.handler.Load().recordings.list(); return len(l) == 1 && !l[0].Live })
}

func TestHostKeysGoWithService(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	s := e.handler.Load()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	key, _ := ssh.NewPublicKey(pub)
	has := func(want ...string) {
		t.Helper()
		var got []string
		for _, id := range []string{"ui/box", "ui/box 1:22", "ui/box2 1:22", "site/box 1:22", "office/box 1:22"} {
			if s.hostKeys.Get(id) != "" {
				got = append(got, id)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("keys of %q, want %q", got, want)
		}
	}
	for _, id := range []string{"ui/box", "ui/box 1:22", "ui/box2 1:22", "site/box 1:22", "office/box 1:22"} {
		if err := s.hostKeys.Set(id, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.ui.AddService(config.Service{Name: "box", Type: "ssh", Target: "1:22"}); err != nil {
		t.Fatal(err)
	}
	e.manage(200, "DELETE", "/api/services/box", "{}")
	has("ui/box2 1:22", "site/box 1:22", "office/box 1:22")
	e.manage(404, "DELETE", "/api/clusters/site/in", "{}") // not a cluster of ours
	has("ui/box2 1:22", "site/box 1:22", "office/box 1:22")
}
