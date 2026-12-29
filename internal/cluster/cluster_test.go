package cluster

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

func openDB(t *testing.T, dir string) *store.Store {
	t.Helper()
	db, err := store.Open("", dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func start(t *testing.T, cfg *config.Config) *Cluster {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	n, err := New(cfg, openDB(t, cfg.DataDir), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if cfg.Listen != nil {
		l, err := net.Listen("tcp", cfg.Listen.Address)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Listen.Address = l.Addr().String()
		fingerprints.Store(cfg.Listen.Address, n.fingerprint)
		gs := n.NewGRPCServer()
		go gs.Serve(l)
		t.Cleanup(gs.Stop)
	}
	go n.Run(ctx)
	return n
}

// greeter closes right after writing, so nothing may be lost at the end.
func greeter(t *testing.T, text string) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.WriteString(c, text); c.Close() }()
		}
	}()
	return l.Addr().String()
}

const tok = "0123456789abcdef"

var fingerprints sync.Map // by address, see start

func connect(name, addr, token string) config.Connect {
	f, _ := fingerprints.Load(addr)
	return config.Connect{Name: name, Address: addr, Token: config.JoinToken(token, f.(string))}
}

func online(n *Cluster, peer string) bool {
	for _, s := range n.Clusters() {
		if s.Name == peer {
			return s.Online
		}
	}
	return false
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out")
		}
	}
}

// b accepts a and at the same time connects to c.
func TestChain(t *testing.T) {
	t.Parallel()
	text := func(s string) string { return strings.Repeat(s, 100_000) }
	svc := func(s string) []config.Service {
		return []config.Service{{Name: "hi", Type: "ssh", Target: greeter(t, text(s))}}
	}
	listen := func() *config.Listener { return &config.Listener{Address: "127.0.0.1:0"} }

	cc := &config.Config{Name: "c", Listen: listen(), Peers: []config.Peer{{Name: "b", Token: tok}}, Services: svc("c")}
	c := start(t, cc)
	bc := &config.Config{Name: "b", Listen: listen(), Peers: []config.Peer{{Name: "a", Token: tok}},
		Connect: []config.Connect{connect("c", cc.Listen.Address, tok)}, Services: svc("b")}
	b := start(t, bc)
	a := start(t, &config.Config{Name: "a", Connect: []config.Connect{connect("b", bc.Listen.Address, tok)}, Services: svc("a")})
	eventually(t, func() bool { return online(a, "b") && online(b, "a") && online(b, "c") && online(c, "b") })

	for _, x := range []struct {
		from *Cluster
		to   string
	}{{a, "a"}, {b, "a"}, {c, "b"}} {
		for range 20 {
			conn, err := x.from.Dial(context.Background(), x.to, "hi")
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(conn)
			conn.Close()
			if err != nil || string(got) != text(x.to) {
				t.Fatalf("%s -> %s: %d bytes, %v", x.from.cfg.Name, x.to, len(got), err)
			}
		}
		if _, err := x.from.Dial(context.Background(), x.to, "secret"); !errors.Is(err, ErrNotFound) {
			t.Errorf("undeclared service: %v", err)
		}
	}
	for _, x := range []struct {
		from *Cluster
		to   string
	}{{a, "b"}, {b, "c"}, {a, "c"}, {c, "a"}} {
		if conn, err := x.from.Dial(context.Background(), x.to, "hi"); err == nil {
			conn.Close()
			t.Errorf("%s must not reach %s", x.from.Name(), x.to)
		}
		if got := x.from.Services(x.to); len(got) != 0 {
			t.Errorf("%s sees services of %s: %v", x.from.Name(), x.to, got)
		}
	}

	// The accepting side itself refuses, whatever a modified peer tries.
	cc2, err := newClient(bc.Listen.Address, b.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer cc2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, metaCluster, "a", metaAuth, "Bearer "+tok, "hopgate-service", "hi")
	stream, err := pb.NewTunnelClient(cc2).Data(ctx)
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.NotFound {
		t.Errorf("a peer asking for our service: %v", err)
	}
}

func TestRejected(t *testing.T) {
	t.Parallel()
	sc := &config.Config{Name: "s", Listen: &config.Listener{Address: "127.0.0.1:0"}, Peers: []config.Peer{{Name: "a", Token: tok}, {Name: "b", Token: tok + "b"}}}
	s := start(t, sc)
	start(t, &config.Config{Name: "a", Connect: []config.Connect{connect("s", sc.Listen.Address, tok+"b")}})
	liar := start(t, &config.Config{Name: "b", Connect: []config.Connect{connect("other", sc.Listen.Address, tok+"b")}})
	time.Sleep(500 * time.Millisecond)
	if online(s, "a") {
		t.Error("wrong token accepted")
	}
	if online(liar, "other") || online(liar, "s") {
		t.Error("name mismatch accepted")
	}
}

// Two clusters that dial each other must not fight over the link.
func TestMutual(t *testing.T) {
	t.Parallel()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	bc := &config.Config{Name: "b", DataDir: t.TempDir(), Listen: &config.Listener{Address: addr}, Peers: []config.Peer{{Name: "a", Token: tok}}}
	forA, err := PeerToken(bc, openDB(t, bc.DataDir), "a") // before b has ever started
	if err != nil {
		t.Fatal(err)
	}
	ac := &config.Config{Name: "a", Listen: &config.Listener{Address: "127.0.0.1:0"}, Peers: []config.Peer{{Name: "b", Token: tok}},
		Connect: []config.Connect{{Name: "b", Address: addr, Token: forA}}}
	a := start(t, ac)
	bc.Connect = []config.Connect{connect("a", ac.Listen.Address, tok)}
	b := start(t, bc)
	count := func(n *Cluster) int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.links) }
	eventually(t, func() bool { return count(a) == 2 && count(b) == 2 })
	if got := len(a.Clusters()); got != 2 {
		t.Errorf("%d clusters listed", got)
	}
}
