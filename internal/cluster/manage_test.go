package cluster

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/itmisx/hopgate/internal/config"
)

func pair(t *testing.T) (root, leaf *Cluster, to config.Connect) {
	rc := &config.Config{Name: "root", DataDir: t.TempDir(), Listen: &config.Listener{Address: "127.0.0.1:0"}}
	root = start(t, rc)
	leaf = start(t, &config.Config{Name: "leaf", DataDir: t.TempDir(), HTTP: &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: "http://x"}})
	eventually(t, func() bool { leaf.mu.Lock(); defer leaf.mu.Unlock(); return leaf.runCtx != nil })
	return root, leaf, config.Connect{Address: rc.Listen.Address}
}

func linkOf(c *Cluster, name string) LinkStatus {
	for _, s := range c.Clusters() {
		if s.Name == name {
			return s.Links[0]
		}
	}
	return LinkStatus{}
}

func TestJoin(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)
	join := func(token string) error {
		to.Token = token
		_, err := leaf.Join(context.Background(), to)
		return err
	}
	if err := join("wrong"); err == nil || !strings.Contains(err.Error(), "令牌") {
		t.Fatalf("wrong token: %v", err)
	}
	token, _ := root.NewJoinToken()
	if err := join(" " + token + "\n"); err != nil {
		t.Fatal(err)
	}
	both := func(want bool) func() bool {
		return func() bool { return online(root, "leaf") == want && online(leaf, "root") == want }
	}
	eventually(t, both(true))
	if err := join(token); err == nil {
		t.Error("token worked twice")
	}
	token, _ = root.NewJoinToken()
	if err := join(token); err == nil || !strings.Contains(err.Error(), "已存在名为 leaf") {
		t.Errorf("a token must not take over an existing name: %v", err)
	}
	expired, _ := root.NewJoinToken()
	root.mu.Lock()
	root.tokens[hash(expired)] = time.Now().Add(-time.Second)
	root.mu.Unlock()
	if err := join(expired); err == nil {
		t.Error("expired token accepted")
	}

	// Either side can suspend the link.
	for _, x := range []struct {
		c       *Cluster
		peer    string
		inbound bool
	}{{root, "leaf", true}, {leaf, "root", false}} {
		if err := x.c.SetLinkEnabled(x.peer, x.inbound, false); err != nil {
			t.Fatal(err)
		}
		eventually(t, both(false))
		if x.inbound {
			eventually(t, func() bool { return strings.Contains(linkOf(leaf, "root").Error, "停用") })
		}
		if l := linkOf(x.c, x.peer); !l.Disabled || !l.Managed {
			t.Errorf("%+v", l)
		}
		if err := x.c.SetLinkEnabled(x.peer, x.inbound, true); err != nil {
			t.Fatal(err)
		}
		eventually(t, both(true))
	}

	// Both sides come back after a restart, without the token.
	again, err := New(leaf.cfg, leaf.db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if len(again.state.Connect) != 1 || again.state.Connect[0].Token == token {
		t.Errorf("saved: %+v", again.state.Connect)
	}

	if err := root.RemoveLink("leaf", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, both(false))
	eventually(t, func() bool { return strings.Contains(linkOf(leaf, "root").Error, "移除") })
	if err := root.RemoveLink("leaf", true); err != ErrNotFound {
		t.Errorf("removed twice: %v", err)
	}
	// Joining again replaces the stale entry.
	token, _ = root.NewJoinToken()
	if err := join(token); err != nil {
		t.Fatal(err)
	}
	eventually(t, both(true))
	if err := leaf.RemoveLink("root", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, both(false))
	if got := len(leaf.Clusters()); got != 1 {
		t.Errorf("%d clusters left", got)
	}
}

func TestServices(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)
	to.Token, _ = root.NewJoinToken()
	if _, err := leaf.Join(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return online(root, "leaf") && online(leaf, "root") })

	read := func(from *Cluster, cluster string) string {
		c, err := from.Dial(context.Background(), cluster, "hi")
		if err != nil {
			return err.Error()
		}
		defer c.Close()
		b, _ := io.ReadAll(c)
		return string(b)
	}
	// Changes reach the other side over the existing link.
	if err := leaf.AddService(config.Service{Name: "hi", Type: "ssh", Target: greeter(t, "one")}); err != nil {
		t.Fatal(err)
	}
	if err := leaf.AddService(config.Service{Name: "hi", Type: "shell"}); err != ErrExists {
		t.Errorf("duplicate: %v", err)
	}
	eventually(t, func() bool { return root.Service("leaf", "hi") != nil })
	if got := read(root, "leaf"); got != "one" {
		t.Errorf("got %q", got)
	}
	two := greeter(t, "two")
	if err := leaf.UpdateService("hi", func(s config.Service) (config.Service, error) { s.Target = two; return s, nil }); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return root.Service("leaf", "hi").Target == two })
	if got := read(root, "leaf"); got != "two" {
		t.Errorf("got %q", got)
	}

	// Removing it also ends open connections.
	if err := leaf.UpdateService("hi", func(config.Service) (config.Service, error) {
		return config.Service{Type: "shell", Command: "/bin/sh"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	open, err := root.Dial(context.Background(), "leaf", "hi")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := leaf.RemoveService("hi"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { io.Copy(io.Discard, open); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("connection to a removed service stays open")
	}
	eventually(t, func() bool { return root.Service("leaf", "hi") == nil })
	if got := read(root, "leaf"); !strings.Contains(got, ErrNotFound.Error()) {
		t.Errorf("got %q", got)
	}
}

func TestStaticWins(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Name: "a", DataDir: t.TempDir(), Listen: &config.Listener{Address: "127.0.0.1:0"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := openDB(t, cfg.DataDir)
	c, err := New(cfg, db, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddService(config.Service{Name: "x", Type: "web", Target: "http://old:1"}); err != nil {
		t.Fatal(err)
	}
	cfg.Services = []config.Service{{Name: "x", Type: "web", Target: "http://new:1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if c, err = New(cfg, db, log); err != nil {
		t.Fatal(err)
	}
	if got := c.Services("a"); len(got) != 1 || got[0].Target != "http://new:1" {
		t.Errorf("%v", got)
	}
	if err := c.RemoveService("x"); err != ErrStatic {
		t.Errorf("%v", err)
	}
}
