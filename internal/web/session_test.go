package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

func TestSessionExpiry(t *testing.T) {
	t.Parallel()
	a := newAuth()
	a.ttl, a.max = 300*time.Millisecond, 900*time.Millisecond
	idle, busy := &session{user: "idle"}, &session{user: "busy"}
	begin := time.Now()
	idleID, busyID := a.add(idle), a.add(busy)
	if _, more := busy.left(); !more {
		t.Error("cannot be renewed")
	}
	for time.Since(begin) < 600*time.Millisecond {
		time.Sleep(20 * time.Millisecond)
		busy.touch()
	}
	if idle.ctx.Err() == nil || a.session(idleID) != nil {
		t.Error("idle session lives on")
	}
	if busy.ctx.Err() != nil || a.session(busyID) == nil {
		t.Error("busy session ended")
	}
	for busy.ctx.Err() == nil && time.Since(begin) < 3*time.Second {
		time.Sleep(20 * time.Millisecond)
		busy.touch()
	}
	if d := time.Since(begin); d < 850*time.Millisecond || d > 2*time.Second {
		t.Errorf("ended after %v", d)
	}
	if a.session(busyID) != nil {
		t.Error("still known")
	}
}

func TestSessionLength(t *testing.T) {
	t.Parallel()
	a := newAuth()
	for method, want := range map[string]time.Duration{methodPassword: sessionMax, methodOIDC: oidcMax} {
		s := &session{method: method}
		a.add(s)
		s.touch()
		if d := time.Until(s.end); d > want || d < want-time.Minute || s.expires.After(s.end) {
			t.Errorf("%s: %v", method, d)
		}
		if age := a.age(s); age < 0 || age > time.Minute {
			t.Errorf("%s: age %v", method, age)
		}
	}
	// One that was saved with a longer time does not get it.
	db := openDB(t, t.TempDir())
	a.keepIn(db, slog.New(slog.DiscardHandler))
	for _, s := range a.sessions {
		s.end = time.Now().Add(sessionMax - time.Hour)
	}
	a.save()
	a.saver.Flush(time.Minute)
	b := newAuth()
	b.keepIn(db, a.log)
	n := 0
	if err := b.restore(func(savedSession) *session { n++; return &session{method: methodOIDC} }); err != nil || n != 2 || len(b.sessions) != 0 {
		t.Errorf("restored %d of %d: %v", len(b.sessions), n, err)
	}
}

func TestExpiryEndsTerminal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.handler.Load().auth.ttl = 1500 * time.Millisecond
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := e.term(ctx, "local")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":80,"rows":24}`))
	done := make(chan time.Time, 1)
	go func() {
		for {
			if _, _, err := c.Read(ctx); err != nil {
				done <- time.Now()
				return
			}
		}
	}()
	begin := time.Now()
	for time.Since(begin) < 2500*time.Millisecond { // typing keeps it going, looking at the list does not
		c.Write(ctx, websocket.MessageBinary, []byte(" "))
		time.Sleep(100 * time.Millisecond)
	}
	stopped := time.Now()
	for time.Since(stopped) < time.Second {
		e.get(e.con + "/api/me")
		time.Sleep(100 * time.Millisecond)
	}
	if d := (<-done).Sub(stopped); d < 500*time.Millisecond || d > 5*time.Second {
		t.Errorf("terminal ended %v after the last key", d)
	}
	if resp, _ := e.get(e.con + "/api/me"); resp.StatusCode != 401 {
		t.Errorf("still logged in: %d", resp.StatusCode)
	}
}

func TestRenew(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.manage(401, "POST", "/api/session/renew", "{}")
	e.login()
	left := func() int {
		var me struct {
			ExpiresIn int
			Renewable bool
		}
		_, body := e.get(e.con + "/api/me")
		if err := json.Unmarshal([]byte(body), &me); err != nil || !me.Renewable {
			t.Errorf("me: %s", body)
		}
		return me.ExpiresIn
	}
	time.Sleep(1100 * time.Millisecond)
	before := left()
	e.manage(204, "POST", "/api/session/renew", "{}")
	if after := left(); after <= before || after > int(sessionTTL.Seconds()) {
		t.Errorf("from %d to %d", before, after)
	}
}

func TestHostKeyBelongsToAddress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	s := e.handler.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// answer is the first message after trying to log in.
	answer := func() (typ, msg string) {
		c := e.term(ctx, "box")
		defer c.Close(closedByUser, "")
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","username":"root","password":"pw","cols":80,"rows":24}`))
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m termMsg
			if json.Unmarshal(b, &m); m.Type != "hostkey" {
				return typ + m.Type, m.Message
			}
			typ = "asked, "
			c.Write(ctx, websocket.MessageText, []byte(`{"type":"accept"}`))
		}
	}
	add := func(svc config.Service) {
		t.Helper()
		if err := e.remote.AddService(svc); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return e.ui.Service("office", svc.Name) != nil })
	}
	first, second := sshServer(t), sshServer(t)
	add(config.Service{Name: "box", Type: "ssh", Target: first})
	expect := func(want string) {
		t.Helper()
		if typ, msg := answer(); typ != want {
			t.Fatalf("got %s %q, want %s", typ, msg, want)
		}
	}
	expect("asked, ready")
	expect("ready")

	// Another server is a new one, not a forged one.
	if err := e.remote.UpdateService("box", func(old config.Service) (config.Service, error) {
		old.Target = second
		return old, nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.ui.Service("office", "box").Target == second })
	expect("asked, ready")

	// Entries without an address are still good and get one.
	id := "office/box " + second
	key, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(s.hostKeys.Get(id)))
	s.hostKeys.Delete(id)
	s.hostKeys.Set("office/box", key)
	expect("ready")
	if s.hostKeys.Get("office/box") != "" || s.hostKeys.Get(id) == "" {
		t.Error("entry not upgraded")
	}

	// A different key on the same address is refused until an admin resets it.
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewPublicKey(pub)
	s.hostKeys.Set(id, other)
	if typ, msg := answer(); typ != "error" || !strings.Contains(msg, "主机密钥已变更") {
		t.Fatalf("changed key: %s %s", typ, msg)
	}
	if _, body := e.get(e.con + "/api/clusters"); strings.Count(body, `"hostKey":true`) != 1 {
		t.Errorf("clusters: %s", body)
	}
	e.manage(200, "DELETE", "/api/host-keys/office/box", "{}")
	e.manage(404, "DELETE", "/api/host-keys/office/box", "{}")
	e.manage(404, "DELETE", "/api/host-keys/office/managed", "{}") // kept over there
	expect("asked, ready")

	// Keys of services this cluster logs in to itself.
	if err := e.ui.AddService(config.Service{Name: "own", Type: "ssh", Target: first, Username: "root", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	e.manage(404, "DELETE", "/api/host-keys/ui/own", "{}")
	conn, err := e.ui.Dial(ctx, "ui", "own")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	e.manage(200, "DELETE", "/api/host-keys/ui/own", "{}")
	if e.ui.HasHostKey("own") {
		t.Error("not forgotten")
	}
}

func TestLoginsOutlastRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	read := func() []byte {
		t.Helper()
		e.handler.Load().auth.saver.Flush(time.Minute)
		b, err := e.db.Get(store.Sessions)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	status := func() int {
		resp, _ := e.get(e.con + "/api/recordings")
		return resp.StatusCode
	}
	cfg := &config.Config{Name: "ui", DataDir: e.dataDir, HTTP: &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: e.base}}
	restart := func(want int) {
		t.Helper()
		read()
		s, err := New(cfg, e.db, e.ui, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		e.handler.Store(s)
		if got := status(); got != want {
			t.Errorf("after a restart: %d, want %d", got, want)
		}
	}
	restart(200)
	b := read()
	if len(b) == 0 {
		t.Fatal("not saved")
	}
	u, _ := url.Parse(e.con)
	for _, c := range e.client.Jar.Cookies(u) {
		if strings.Contains(string(b), c.Value) {
			t.Errorf("%s is in the database", c.Name)
		}
	}

	// Rights are looked up again.
	us := e.handler.Load().users
	us.changeUser(firstAccount, func(_ *userState, u *user) error { u.Admin, u.Roles = false, []string{"viewer"}; return nil })
	restart(200)
	if resp, _ := e.get(e.con + "/api/audit"); resp.StatusCode != 403 {
		t.Errorf("still an administrator: %d", resp.StatusCode)
	}
	// So is whether the login is still possible.
	us.changeUser(firstAccount, func(_ *userState, u *user) error { u.Disabled = true; return nil })
	restart(401)
	us.changeUser(firstAccount, func(_ *userState, u *user) error { u.Disabled, u.Admin = false, true; return nil })
	e.login()
	restart(200)
	secret := newTOTPSecret()
	us.changeUser(firstAccount, func(_ *userState, u *user) error { u.TOTPSecret = secret; return nil })
	restart(401)
	us.changeUser(firstAccount, func(_ *userState, u *user) error { u.TOTPSecret = ""; return nil })

	// Changing one's own password keeps the login, logging out ends it.
	e.login()
	e.post("/api/account/password", `{"password":"secret-password","newPassword":"another-password"}`)
	restart(200)
	saved := read()
	e.post("/api/logout", "")
	restart(401)
	if after := read(); string(after) == string(saved) || strings.Contains(string(after), "account") {
		t.Errorf("logged out, but saved: %s", after)
	}
	if err := e.db.Put(store.Sessions, []byte("{cut off")); err != nil {
		t.Fatal(err)
	}
	restart(401)
}
