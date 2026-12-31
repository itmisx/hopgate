package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/store"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

const token = "0123456789abcdef0123456789abcdef"

type env struct {
	tunnel  string // where clusters connect
	t       *testing.T
	base    string // public URL
	con     string // console
	token   string
	client  *http.Client
	uiAddr  string
	plain   *httptest.Server
	secure  *httptest.Server
	dataDir string
	db      *store.Store
	stopNet func()
	remote  *cluster.Cluster
	ui      *cluster.Cluster
	handler atomic.Pointer[Server]
}

func openDB(t *testing.T, dir string) *store.Store {
	t.Helper()
	db, err := store.Open("", dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newEnv(t *testing.T, subdomains bool) *env {
	e := &env{t: t, dataDir: t.TempDir()}
	e.db = openDB(t, e.dataDir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := upstream()
	e.plain, e.secure = httptest.NewServer(h), httptest.NewTLSServer(h)
	t.Cleanup(e.plain.Close)
	t.Cleanup(e.secure.Close)

	uiLis, tunLis := listen(t), listen(t)
	e.uiAddr, e.tunnel = uiLis.Addr().String(), tunLis.Addr().String()
	_, uiPort, _ := net.SplitHostPort(e.uiAddr)
	e.base = "http://tunnel.test:" + uiPort
	e.con = e.base + "/@hopgate"

	ui := &config.Config{Name: "ui", DataDir: e.dataDir, HTTP: &config.HTTP{
		Listener: config.Listener{Address: e.uiAddr}, PublicURL: e.base, Subdomains: subdomains,
	}}
	sshAddr := sshServer(t)
	svc := &config.Config{Name: "office", DataDir: t.TempDir(), Services: []config.Service{
		{Name: "app", Type: "web", Target: e.plain.URL},
		{Name: "vhost", Type: "web", Target: e.plain.URL, HostHeader: "app.internal"},
		{Name: "tls", Type: "web", Target: e.secure.URL, InsecureSkipVerify: true},
		{Name: "tls-strict", Type: "web", Target: e.secure.URL},
		{Name: "down", Type: "web", Target: "http://127.0.0.1:1"},
		{Name: "shell", Type: "ssh", Target: sshAddr},
		{Name: "managed", Type: "ssh", Target: sshAddr, Username: "root", Password: "pw"},
		{Name: "bad-login", Type: "ssh", Target: sshAddr, Username: "root", Password: "no"},
		{Name: "local", Type: "shell", Command: "/bin/sh"},
	}}
	ui.Listen = &config.Listener{Address: tunLis.Addr().String()}
	ui.Peers = []config.Peer{{Name: svc.Name, Token: token}}
	svc.Connect = []config.Connect{{Name: ui.Name, Address: tunLis.Addr().String()}}
	forSvc, err := cluster.PeerToken(ui, e.db, svc.Name)
	if err != nil {
		t.Fatal(err)
	}
	svc.Connect[0].Token = forSvc
	for _, c := range []*config.Config{ui, svc} {
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}

	uiCluster, err := cluster.New(ui, e.db, log)
	if err != nil {
		t.Fatal(err)
	}
	svcCluster, err := cluster.New(svc, openDB(t, svc.DataDir), log)
	if err != nil {
		t.Fatal(err)
	}
	e.remote = svcCluster
	gs := uiCluster.NewGRPCServer()
	go gs.Serve(tunLis)
	t.Cleanup(gs.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	e.stopNet = cancel
	t.Cleanup(cancel)
	go svcCluster.Run(ctx)

	s, err := New(ui, e.db, uiCluster, log)
	if err != nil {
		t.Fatal(err)
	}
	pw, err := ResetAccount(e.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.users.changePassword(firstAccount, pw, "secret-password"); err != nil {
		t.Fatal(err)
	}
	e.ui = uiCluster
	e.handler.Store(s)
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.handler.Load().ServeHTTP(w, r) })}
	go hs.Serve(uiLis)
	t.Cleanup(func() {
		hs.Close()
		// Recordings are still written to until the sessions have ended.
		s := e.handler.Load()
		s.files.mu.Lock()
		for _, t := range s.files.terms {
			t.cancel()
		}
		s.files.mu.Unlock()
		waitFor(t, func() bool {
			s.recordings.mu.Lock()
			defer s.recordings.mu.Unlock()
			return len(s.recordings.live) == 0
		})
	})

	jar, _ := cookiejar.New(nil)
	e.client = &http.Client{Jar: jar, Timeout: 20 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the test provider's certificate
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "127.0.0.1:") {
				return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", e.uiAddr) // resolves *.tunnel.test
		},
	}}
	waitFor(t, func() bool { return uiCluster.Services("office") != nil && e.remote.Clusters()[1].Online })
	return e
}

func listen(t *testing.T) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out")
		}
	}
}

func upstream() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method, "uri": r.RequestURI, "host": r.Host, "body": string(b), "cookie": r.Header.Get("Cookie"),
			"origin": r.Header.Get("Origin"), "proto": r.Header.Get("X-Forwarded-Proto"),
		})
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(map[bool]int{true: 307, false: 302}[r.Method == "POST"])
	})
	mux.HandleFunc("/moved/{code}", func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.PathValue("code"))
		w.Header().Set("Location", "https://example.com/")
		w.Header().Set("Cache-Control", "max-age=60")
		w.WriteHeader(code)
	})
	mux.HandleFunc("/set-cookie", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "app=1; Path=/; Domain=app.internal; Secure; HttpOnly; SameSite=None")
		w.Header().Add("Set-Cookie", "hopgate_grant=evil; Path=/")
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body>hi</body></html>")
	})
	mux.HandleFunc("/hash", func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, _ := io.Copy(h, r.Body)
		fmt.Fprintf(w, "%d %x", n, h.Sum(nil))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) { w.Write(big) })
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		// Default options reject an Origin that doesn't match Host.
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"chat"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(-1)
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if string(b) == "bye" {
				c.Close(4001, "see you")
				return
			}
			c.Write(r.Context(), typ, b)
		}
	})
	return mux
}

var big = func() []byte { b := make([]byte, 20<<20); rand.Read(b); return b }()

func (e *env) svc(name string) string {
	return strings.Replace(e.base, "://", "://"+name+"--office.", 1)
}

func (e *env) do(method, u string, body io.Reader, hdr ...string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		e.t.Fatal(err)
	}
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	if strings.HasPrefix(u, e.con+"/api/") {
		req.Header.Set(tokenHeader, e.token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, string(b)
}

func (e *env) get(u string) (*http.Response, string) {
	e.t.Helper()
	return e.do("GET", u, nil, "Accept", "text/html")
}

func (e *env) login() {
	e.t.Helper()
	resp, body := e.do("POST", e.con+"/api/login", strings.NewReader(`{"username":"admin","password":"secret-password"}`), "Origin", e.base)
	e.setToken(body)
	if resp.StatusCode != 200 {
		e.t.Fatalf("login: %d %s", resp.StatusCode, body)
	}
}

func (e *env) setToken(body string) {
	var m struct{ Token string }
	if json.Unmarshal([]byte(body), &m); m.Token != "" {
		e.token = m.Token
	}
}

func decode(t *testing.T, s string) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v in %q", err, s)
	}
	return m
}

func TestAuth(t *testing.T) {
	e := newEnv(t, true)
	status := func(want int, method, u string, hdr ...string) {
		t.Helper()
		if resp, body := e.do(method, u, strings.NewReader(`{"username":"admin","password":"nope"}`), hdr...); resp.StatusCode != want {
			t.Errorf("%s %s: got %d %s, want %d", method, u, resp.StatusCode, body, want)
		}
	}
	status(401, "GET", e.con+"/api/clusters")
	status(401, "GET", e.con+"/api/terminal?cluster=office&service=shell")
	status(401, "GET", e.svc("app")+"/")
	status(401, "POST", e.svc("app")+"/")
	status(403, "POST", e.con+"/api/login", "Origin", e.svc("app"))
	status(401, "POST", e.con+"/api/login", "Origin", e.base)
	status(421, "GET", "http://evil.test/")

	// A page load ends up at the login form and remembers where to go.
	resp, _ := e.get(e.svc("app") + "/deep?a=1")
	if got := resp.Request.URL.Query().Get("next"); got != "/@hopgate/open/office/app?next=%2Fdeep%3Fa%3D1" {
		t.Errorf("next = %q", got)
	}
	e.login()
	_, body := e.get(e.base + resp.Request.URL.Query().Get("next"))
	if m := decode(t, body); m["uri"] != "/deep?a=1" || m["cookie"] != "" {
		t.Errorf("got %v", m)
	}

	// A grant is bound to its host, tickets work once.
	u, _ := url.Parse(e.svc("app"))
	grant := e.client.Jar.Cookies(u)[0]
	status(401, "GET", e.svc("vhost")+"/", "Cookie", grant.String())
	status(403, "GET", e.con+"/api/terminal?cluster=office&service=shell", "Origin", e.svc("app"))

	status(204, "POST", e.con+"/api/logout", "Origin", e.base)
	status(401, "GET", e.svc("app")+"/")
}

func TestTicketSingleUse(t *testing.T) {
	a := newAuth()
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{expires: time.Now().Add(time.Hour), ctx: ctx, cancel: cancel}
	tk := a.newTicket(s, "a--b")
	if _, ok := a.redeem(tk, "x--b"); ok {
		t.Error("redeemed for another host")
	}
	tk = a.newTicket(s, "a--b")
	id, ok := a.redeem(tk, "a--b")
	if !ok || a.granted(id, "a--b") == nil || a.granted(id, "x--b") != nil {
		t.Error("grant is wrong")
	}
	if _, ok := a.redeem(tk, "a--b"); ok {
		t.Error("ticket reused")
	}
	cancel()
	if a.granted(id, "a--b") != nil {
		t.Error("grant outlives logout")
	}
}

func TestProxy(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	for _, s := range []string{"app", "vhost", "tls"} {
		if resp, body := e.get(e.con + "/open/office/" + s); resp.StatusCode != 200 {
			t.Fatalf("open %s: %d %s", s, resp.StatusCode, body)
		}
	}
	port := e.base[strings.LastIndex(e.base, ":"):]

	_, body := e.do("POST", e.svc("app")+"/x%2Fy?q=a;b&c=%zz", strings.NewReader("hi"), "Origin", e.svc("app"))
	m := decode(t, body)
	if m["uri"] != "/x%2Fy?q=a;b&c=%zz" || m["body"] != "hi" || m["host"] != "app--office.tunnel.test"+port || m["proto"] != "http" {
		t.Errorf("app got %v", m)
	}
	_, body = e.do("POST", e.svc("vhost")+"/", nil, "Origin", e.svc("vhost"))
	if m = decode(t, body); m["host"] != "app.internal" || m["origin"] != "http://app.internal" {
		t.Errorf("vhost got %v", m)
	}

	for _, c := range []struct{ svc, to, want string }{
		{"app", "/rel?x=1", e.svc("app") + "/rel?x=1"},
		{"app", "next", e.svc("app") + "/next"},
		{"app", e.plain.URL + "/abs", e.svc("app") + "/abs"},
		{"app", strings.TrimPrefix(e.plain.URL, "http:") + "/noscheme", e.svc("app") + "/noscheme"},
		{"app", "http://app--office.tunnel.test/noport", e.svc("app") + "/noport"},
		{"app", e.secure.URL + "/other", e.svc("tls") + "/other"},
		{"vhost", "http://app.internal/named", e.svc("vhost") + "/named"},
		{"tls", e.secure.URL + "/abs", e.svc("tls") + "/abs"},
	} {
		resp, _ := e.get(e.svc(c.svc) + "/redirect?to=" + url.QueryEscape(c.to))
		if got := resp.Request.URL.String(); got != c.want || resp.StatusCode != 200 {
			t.Errorf("%s redirect to %s ended at %s (%d), want %s", c.svc, c.to, got, resp.StatusCode, c.want)
		}
	}
	// 307 keeps method and body.
	_, body = e.do("POST", e.svc("app")+"/redirect?to="+url.QueryEscape(e.plain.URL+"/p"), strings.NewReader("keep"))
	if m = decode(t, body); m["method"] != "POST" || m["body"] != "keep" {
		t.Errorf("307 got %v", m)
	}
	// External redirects stay as they are.
	e.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, _ := e.get(e.svc("app") + "/redirect?to=https://example.com/a")
	if l := resp.Header.Get("Location"); l != "https://example.com/a" {
		t.Errorf("external redirect became %s", l)
	}
	// Permanent ones must not outlast a change of the target.
	for code, want := range map[int]string{301: "no-store", 308: "no-store", 302: "max-age=60", 307: "max-age=60"} {
		resp, _ := e.get(fmt.Sprintf("%s/moved/%d", e.svc("app"), code))
		if c := resp.Header.Values("Cache-Control"); resp.StatusCode != code || len(c) != 1 || c[0] != want {
			t.Errorf("%d became %d with Cache-Control %q, want %s", code, resp.StatusCode, c, want)
		}
	}
	e.client.CheckRedirect = nil

	resp, _ = e.get(e.svc("app") + "/set-cookie")
	if c := resp.Header.Values("Set-Cookie"); len(c) != 1 || c[0] != "app=1; Path=/; HttpOnly" {
		t.Errorf("cookies %q", c)
	}
	if _, body = e.get(e.svc("app") + "/"); decode(t, body)["cookie"] != "app=1" {
		t.Errorf("upstream saw cookies %s", body)
	}

	if resp, _ := e.get(e.con + "/open/office/down"); resp.StatusCode != 502 {
		t.Errorf("down: %d", resp.StatusCode)
	}
	if resp, _ := e.get(e.con + "/open/office/tls-strict"); resp.StatusCode != 502 {
		t.Errorf("bad certificate accepted: %d", resp.StatusCode)
	}

	// Large bodies survive intact in both directions.
	if _, body = e.get(e.svc("app") + "/big"); body != string(big) {
		t.Errorf("download corrupted, %d bytes", len(body))
	}
	_, body = e.do("POST", e.svc("app")+"/hash", bytes.NewReader(big))
	if want := fmt.Sprintf("%d %x", len(big), sha256.Sum256(big)); body != want {
		t.Errorf("upload: %s", body)
	}

	// Streamed responses arrive before the upstream finishes.
	req, _ := http.NewRequest("GET", e.svc("app")+"/sse", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := e.client.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if l, err := bufio.NewReader(resp.Body).ReadString('\n'); l != "data: one\n" {
		t.Errorf("sse: %q %v", l, err)
	}
	cancel()
	resp.Body.Close()

	// Losing the link takes the cluster offline.
	e.stopNet()
	waitFor(t, func() bool { r, _ := e.get(e.svc("app") + "/"); return r.StatusCode == 502 })
}

func TestWebSocket(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, s := range []string{"app", "vhost", "tls"} {
		e.get(e.con + "/open/office/" + s)
		c, _, err := websocket.Dial(ctx, e.svc(s)+"/ws", &websocket.DialOptions{
			HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, Subprotocols: []string{"chat"},
			HTTPHeader: http.Header{"Origin": {e.svc(s)}},
		})
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		c.SetReadLimit(-1)
		if c.Subprotocol() != "chat" {
			t.Errorf("%s: subprotocol %q", s, c.Subprotocol())
		}
		for _, msg := range [][]byte{[]byte("hello"), big[:1<<20]} {
			if err := c.Write(ctx, websocket.MessageBinary, msg); err != nil {
				t.Fatal(err)
			}
			if _, got, err := c.Read(ctx); err != nil || !bytes.Equal(got, msg) {
				t.Fatalf("%s: echo of %d bytes: got %d, %v", s, len(msg), len(got), err)
			}
		}
		if s == "tls" {
			// Logging out cuts open sockets.
			e.do("POST", e.con+"/api/logout", nil, "Origin", e.base)
			if _, _, err := c.Read(ctx); err == nil || ctx.Err() != nil {
				t.Errorf("socket survived logout: %v", err)
			}
			continue
		}
		c.Write(ctx, websocket.MessageText, []byte("bye"))
		if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != 4001 {
			t.Errorf("%s: close status lost: %v", s, err)
		}
	}
}

func (e *env) term(ctx context.Context, service string) *websocket.Conn {
	e.t.Helper()
	c, _, err := websocket.Dial(ctx, e.con+"/api/terminal?cluster=office&service="+service, &websocket.DialOptions{
		HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {e.base}}, Subprotocols: []string{terminalProtocol, e.token},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close(closedByUser, "") })
	return c
}

func TestSSH(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	send := func(c *websocket.Conn, m termMsg) {
		b, _ := json.Marshal(m)
		c.Write(ctx, websocket.MessageText, b)
	}
	expect := func(c *websocket.Conn, typ string) termMsg {
		t.Helper()
		var m termMsg
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(b, &m); m.Type != typ {
			t.Fatalf("got %s, want %s", b, typ)
		}
		return m
	}
	output := func(c *websocket.Conn, want string) {
		t.Helper()
		var got string
		for !strings.Contains(got, want) {
			typ, b, err := c.Read(ctx)
			if err != nil || typ != websocket.MessageBinary {
				t.Fatalf("got %q then %s %v, want %q", got, b, err, want)
			}
			got += string(b)
		}
	}
	start := termMsg{Type: "start", Username: "root", Password: "pw", Cols: 100, Rows: 30}

	// Declining the host key stores nothing.
	c := e.term(ctx, "shell")
	send(c, start)
	expect(c, "hostkey")
	send(c, termMsg{Type: "reject"})
	expect(c, "error")

	c = e.term(ctx, "shell")
	send(c, start)
	if m := expect(c, "hostkey"); !strings.Contains(m.Message, "SHA256:") {
		t.Errorf("fingerprint %q", m.Message)
	}
	send(c, termMsg{Type: "accept"})
	expect(c, "ready")
	output(c, "xterm-256color 100x30")
	c.Write(ctx, websocket.MessageBinary, []byte("你好"))
	output(c, "你好")
	send(c, termMsg{Type: "resize", Cols: 120, Rows: 40})
	output(c, "resized 120x40")
	c.Write(ctx, websocket.MessageBinary, []byte("\x04"))
	if m := expect(c, "exit"); !strings.Contains(m.Message, "3") {
		t.Errorf("exit %q", m.Message)
	}

	// The key is remembered; a wrong password is reported.
	c = e.term(ctx, "shell")
	bad := start
	bad.Password = "wrong"
	send(c, bad)
	if m := expect(c, "error"); !strings.Contains(m.Message, "认证失败") {
		t.Errorf("error %q", m.Message)
	}
}

func TestSSHChangedHostKey(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewPublicKey(pub)
	h, err := hostkeys.Load(e.db, store.HostKeys)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Set("office/shell", other); err != nil {
		t.Fatal(err)
	}
	// A new UI process reading the same data.
	hk, err := hostkeys.Load(e.db, store.HostKeys)
	if err != nil || hk.Get("office/shell") != hostkeys.Marshal(other) {
		t.Fatal("key not persisted", err)
	}
	cfg := &config.Config{Name: "ui", DataDir: e.dataDir, HTTP: &config.HTTP{PublicURL: e.base}}
	s, err := New(cfg, e.db, e.remote, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, _ := websocket.Accept(w, r, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tm := &webTerm{ws: ws, ctx: ctx, cancel: cancel}
		if err := s.runSSH(tm, "office", "shell"); err != nil {
			tm.send(termMsg{Type: "error", Message: err.Error()})
		}
		ws.Close(1000, "")
	}))
	defer srv.Close()
	c, _, err := websocket.Dial(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(context.Background(), websocket.MessageText, []byte(`{"type":"start","username":"root","password":"pw"}`))
	if _, b, _ := c.Read(context.Background()); !strings.Contains(string(b), "主机密钥已变更") {
		t.Errorf("got %s", b)
	}
}

func TestFixHeadersHTTPS(t *testing.T) {
	c, err := cluster.New(&config.Config{Name: "n"}, openDB(t, t.TempDir()), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cluster: c, subs: true, public: &url.URL{Scheme: "https", Host: "t.example.com"}}
	svc := &pb.Service{Name: "web", Target: "http://10.0.0.5:8080"}
	// An app that ignores X-Forwarded-Proto must not downgrade the browser.
	if got := s.fixLocation("http://web--n.t.example.com/x", "n", svc, "web--n.t.example.com"); got != "https://web--n.t.example.com/x" {
		t.Error(got)
	}
	if got := s.fixSetCookie("a=1; Secure; SameSite=None; domain=10.0.0.5"); got != "a=1; Secure; SameSite=None" {
		t.Error(got)
	}
	for in, want := range map[string]string{"/a?b": "/a?b", "": "/", "//evil": "/", `/\evil`: "/", "http://evil": "/"} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q", in, got)
		}
	}
}

// sshServer runs a tiny SSH server that reports its pty, echoes input and
// exits with status 3 on Ctrl-D.
func sshServer(t *testing.T) string {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if c.User() == "root" && string(pw) == "pw" {
			return nil, nil
		}
		return nil, fmt.Errorf("denied")
	}}
	cfg.AddHostKey(signer)
	lis := listen(t)
	t.Cleanup(func() { lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, reqs, _ := nc.Accept()
					go serveShell(ch, reqs)
				}
			}()
		}
	}()
	return lis.Addr().String()
}

func serveShell(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for r := range reqs {
		switch r.Type {
		case "subsystem":
			r.Reply(true, nil)
			srv, _ := sftp.NewServer(ch)
			go func() { srv.Serve(); ch.Close() }()
		case "pty-req":
			var p struct {
				Term             string
				Cols, Rows, W, H uint32
				Modes            string
			}
			ssh.Unmarshal(r.Payload, &p)
			r.Reply(true, nil)
			fmt.Fprintf(ch, "%s %dx%d\r\n", p.Term, p.Cols, p.Rows)
		case "window-change":
			var p struct{ Cols, Rows, W, H uint32 }
			ssh.Unmarshal(r.Payload, &p)
			if p.Cols != 100 {
				fmt.Fprintf(ch, "resized %dx%d\r\n", p.Cols, p.Rows)
			}
		case "shell":
			r.Reply(true, nil)
			go func() {
				buf := make([]byte, 1024)
				for {
					n, err := ch.Read(buf)
					end := bytes.IndexByte(buf[:n], 4)
					if end >= 0 {
						ch.Write(buf[:end])
					}
					if err != nil || end >= 0 {
						ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{3}))
						ch.Close()
						return
					}
					ch.Write(buf[:n])
				}
			}()
		}
	}
}

func TestSharedOrigin(t *testing.T) {
	e := newEnv(t, false)
	web := e.base
	host := strings.TrimPrefix(web, "http://")

	if resp, _ := e.get(web + "/x"); resp.Request.URL.String() != e.con+"/" {
		t.Errorf("nothing selected: ended at %s", resp.Request.URL)
	}
	e.login()
	resp, body := e.get(e.con + "/open/office/app?next=/deep?a=1")
	if m := decode(t, body); resp.Request.URL.String() != web+"/deep?a=1&_hg=app--office" || m["uri"] != "/deep?a=1" || m["host"] != host || m["cookie"] != "" {
		t.Errorf("at %s got %v", resp.Request.URL, m)
	}
	// Outside of the console every path belongs to a service.
	if _, body = e.get(web + "/api/clusters"); decode(t, body)["uri"] != "/api/clusters" {
		t.Errorf("not proxied: %s", body)
	}

	// Redirects within the service, and to another one.
	for _, c := range []struct{ to, path, mark, host string }{
		{"rel", "/rel", "?_hg=app--office", host},
		{e.plain.URL + "/abs?q=1", "/abs?q=1", "&_hg=app--office", host},
		{e.secure.URL + "/other?q=%2F", "/other?q=%2F", "&_hg=tls--office", host},
		{"http://app.internal/named", "/named", "?_hg=vhost--office", "app.internal"},
	} {
		resp, body := e.get(web + "/redirect?_hg=app--office&to=" + url.QueryEscape(c.to))
		if m := decode(t, body); resp.StatusCode != 200 || resp.Request.URL.String() != web+c.path+c.mark || m["uri"] != c.path || m["host"] != c.host {
			t.Errorf("redirect to %s: %d at %s %s", c.to, resp.StatusCode, resp.Request.URL, body)
		}
	}
	if _, body = e.get(web + "/still"); decode(t, body)["host"] != "app.internal" {
		t.Errorf("not the service opened last: %s", body)
	}

	// Without a parameter or Referer, it is the service opened last.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, web+"/ws", &websocket.DialOptions{
		HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {web}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(ctx, websocket.MessageText, []byte("hi"))
	if _, b, err := c.Read(ctx); string(b) != "hi" {
		t.Errorf("ws: %q %v", b, err)
	}

	if resp, _ = e.do("GET", web+"/sw.js", nil, "Service-Worker", "script"); resp.StatusCode != 403 {
		t.Errorf("service worker: %d", resp.StatusCode)
	}

	e.do("POST", e.con+"/api/logout", nil, "Origin", e.base)
	if resp, _ = e.do("GET", web+"/", nil); resp.StatusCode != 404 {
		t.Errorf("after logout: %d", resp.StatusCode)
	}
}

func TestTerminal(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	open := func(service string) *websocket.Conn {
		c := e.term(ctx, service)
		c.SetReadLimit(-1)
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":101,"rows":31}`))
		return c
	}
	// until collects output up to a match of want, or, if want is "@type",
	// up to a message of that type.
	until := func(c *websocket.Conn, want string) string {
		t.Helper()
		re := regexp.MustCompile(want)
		var out []byte
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %q: %v, got %.300q", want, err, out)
			}
			out = append(out, b...)
			if typ == websocket.MessageText {
				var m termMsg
				if json.Unmarshal(b, &m); "@"+m.Type == want {
					return string(out)
				}
			} else if re.Match(out[max(0, len(out)-len(b)-100):]) {
				return string(out)
			}
		}
	}
	typ := func(c *websocket.Conn, s string) { c.Write(ctx, websocket.MessageBinary, []byte(s)) }

	c := open("local")
	until(c, "@ready")
	typ(c, "stty size; echo sum=$((40+2)) 中文\n")
	if got := until(c, "sum=42 中文"); !strings.Contains(got, "31 101") {
		t.Errorf("size: %q", got)
	}
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":90,"rows":20}`))
	typ(c, "stty size\n")
	until(c, "20 90")
	// All output arrives even if the shell exits right after it.
	typ(c, "stty -echo; seq 1 200000; echo la''st; exit 7\n")
	if got := until(c, "@exit"); !strings.Contains(got, "\r\n200000\r\nlast\r\n") || !strings.Contains(got, "退出码 7") {
		t.Errorf("tail lost: %q", got[max(0, len(got)-200):])
	}

	// Closing the page ends the shell.
	c = open("local")
	until(c, "@ready")
	typ(c, "echo pid=$$=\n")
	m := regexp.MustCompile(`pid=(\d+)=`).FindStringSubmatch(until(c, `pid=\d+=`))
	pid, _ := strconv.Atoi(m[1])
	if p, _ := os.FindProcess(pid); p.Signal(syscall.Signal(0)) != nil {
		t.Fatal("shell is not running")
	}
	c.Close(closedByUser, "")
	waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })

	// SSH with credentials kept by the cluster.
	c = open("managed")
	until(c, "resized 101x31")
	typ(c, "你好")
	until(c, "你好")
	typ(c, "\x04")
	if got := until(c, "@exit"); !strings.Contains(got, "退出码 3") {
		t.Errorf("managed: %q", got)
	}
	if got := until(open("bad-login"), "@error"); !strings.Contains(got, "unable to authenticate") {
		t.Errorf("bad login: %q", got)
	}
}

// A web service's page shares the console's origin and cookies. It must still
// not be able to use the console.
func TestConsoleIsolation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	good := e.token
	for _, token := range []string{"", "guess"} {
		e.token = token
		for _, p := range []string{"/api/me", "/api/clusters", "/api/recordings", "/api/terminal?cluster=office&service=local"} {
			if resp, _ := e.do("GET", e.con+p, nil, "Origin", e.base); resp.StatusCode != 401 {
				t.Errorf("%s with token %q: %d", p, token, resp.StatusCode)
			}
		}
		if code, _ := e.post("/api/account/password", `{"password":"secret-password","newPassword":"other-password"}`); code != 401 {
			t.Errorf("password change with token %q: %d", token, code)
		}
	}
	e.token = good
	if resp, _ := e.do("GET", e.con+"/api/me", nil); resp.StatusCode != 200 {
		t.Errorf("console itself: %d", resp.StatusCode)
	}
	if resp, body := e.do("GET", e.con+"/healthz", nil); resp.StatusCode != 200 || body != "ok\n" {
		t.Errorf("probe: %d %q", resp.StatusCode, body)
	}

	// The token is only readable for a page shown by the browser.
	for dest, want := range map[string]bool{"document": true, "empty": false, "iframe": false, "script": false, "object": false} {
		resp, body := e.do("GET", e.con+"/", nil, "Sec-Fetch-Dest", dest)
		if strings.Contains(body, good) != want {
			t.Errorf("Sec-Fetch-Dest %s: %d, token readable: %v", dest, resp.StatusCode, !want)
		}
		if h := resp.Header; h.Get("Cross-Origin-Opener-Policy") != "same-origin" || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || want && h.Get("Cache-Control") != "no-store" {
			t.Errorf("headers %v", h)
		}
	}
}

func TestKnownHost(t *testing.T) {
	s := &Server{public: &url.URL{Scheme: "http", Host: "t.example.com:8080"}}
	for host, want := range map[string]bool{
		"t.example.com:8080": true, "192.168.1.5:8080": true, "[::1]:8080": true, "localhost:8080": true, "127.0.0.1": true,
		"evil.com:8080": false, "t.example.com:9": false, "x.localhost:8080": false, "1.2.3.4.nip.io": false, "": false,
	} {
		if got := s.knownHost(host); got != want {
			t.Errorf("%s: %v", host, got)
		}
	}
}

// The service opened last belongs to the login: it is forgotten with the next one.
func TestSelectionLastsForLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	at := func(resp *http.Response, want string) {
		t.Helper()
		if got := resp.Request.URL.String(); got != want {
			t.Errorf("ended at %s, want %s", got, want)
		}
	}
	e.login()
	e.get(e.con + "/open/office/app")
	resp, _ := e.do("GET", e.base+"/page", nil, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Site", "none")
	at(resp, e.base+"/page?_hg=app--office")

	u, _ := url.Parse(e.base)
	for _, path := range []string{"/page", "/deep?a=1"} {
		e.get(e.con + "/open/office/app")
		e.client.Jar.SetCookies(u, []*http.Cookie{{Name: e.handler.Load().cookieName(sessionCookie), Path: "/", MaxAge: -1}}) // expired
		resp, _ = e.get(e.base + path)
		at(resp, e.con+"/?next="+url.QueryEscape(mark(path, "app--office")))
		e.login()
		resp, _ = e.get(e.base + path)
		at(resp, e.con+"/")
	}
}
