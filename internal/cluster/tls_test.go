package cluster

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/itmisx/hopgate/internal/certs"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

func TestLinksAreEncrypted(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)

	// Without TLS, not even a valid token gets through.
	cc, err := grpc.NewClient(to.Address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, _ := root.NewJoinToken()
	secret, fingerprint, _ := config.SplitToken(token)
	if r, err := pb.NewTunnelClient(cc).Join(ctx, &pb.JoinRequest{Cluster: "leaf", Token: secret}); err == nil {
		t.Fatalf("joined in clear text: %v", r)
	}

	// Somebody else at that address does not get the token.
	other := &config.Config{Name: "root", DataDir: t.TempDir(), Listen: &config.Listener{Address: "127.0.0.1:0"}}
	start(t, other)
	join := func(addr, token string) error {
		_, err := leaf.Join(ctx, config.Connect{Address: addr, Token: token})
		return err
	}
	if err := join(other.Listen.Address, token); err == nil || !strings.Contains(err.Error(), "指纹不匹配") {
		t.Errorf("wrong server: %v", err)
	}
	if err := join(to.Address, secret); err == nil || !strings.Contains(err.Error(), "加入令牌不完整") {
		t.Errorf("no fingerprint: %v", err)
	}
	if err := join(to.Address, token); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return online(root, "leaf") })
	if b, err := leaf.db.Get(store.Cluster); err != nil || !strings.Contains(string(b), fingerprint) {
		t.Errorf("not remembered: %v", err)
	}
}

func TestLinkCertificateStays(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Name: "c", DataDir: filepath.Join(t.TempDir(), "new"), Listen: &config.Listener{Address: "x"}, Peers: []config.Peer{{Name: "p", Token: tok + ".x"}}}
	db := openDB(t, cfg.DataDir)
	first, err := PeerToken(cfg, db, "p") // before the first start
	if err != nil {
		t.Fatal(err)
	}
	if token, f, ok := config.SplitToken(first); !ok || token != tok+".x" || len(f) != 64 {
		t.Errorf("token %q", first)
	}
	if _, err := PeerToken(cfg, db, "other"); err == nil {
		t.Error("token for an unknown peer")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := New(cfg, db, log)
	if err != nil || first != tok+".x."+c.fingerprint {
		t.Errorf("another certificate: %v", err)
	}
	if err := certs.Reset(db, cfg.Name); err != nil {
		t.Fatal(err)
	}
	if again, err := PeerToken(cfg, db, "p"); err != nil || again == first {
		t.Errorf("not replaced: %v", err)
	}
	if err := db.Put(store.LinkCert, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, db, log); err == nil {
		t.Error("damaged certificate replaced")
	}
}

func TestOldPlainLinks(t *testing.T) {
	t.Parallel()
	to := config.Connect{Name: "root", Address: "127.0.0.1:1", Token: tok}
	if err := to.Validate(); err == nil || !strings.Contains(err.Error(), "incomplete token") {
		t.Errorf("config file: %v", err)
	}
	// One that was added in the console must not keep the program from starting,
	// nor send anything.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Error("connected")
			conn.Close()
		}
	}()
	dir := t.TempDir()
	state := `{"connect":[{"name":"root","address":"` + l.Addr().String() + `","token":"` + tok + `","tls":{"insecure":true}}]}`
	if err := os.WriteFile(filepath.Join(dir, "cluster.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	c := start(t, &config.Config{Name: "leaf", DataDir: dir, HTTP: &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: "http://x"}})
	eventually(t, func() bool { return strings.Contains(linkOf(c, "root").Error, "不再支持未加密的连接") })
}
