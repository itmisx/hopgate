package web

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	idp "github.com/itmisx/oidc"
	"github.com/itmisx/oidc/op"
	"golang.org/x/crypto/bcrypt"

	"github.com/itmisx/hopgate/internal/config"
)

func init() { bcryptCost = bcrypt.MinCost }

func TestTOTP(t *testing.T) {
	// RFC 6238, appendix B, shortened to 6 digits.
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for sec, want := range map[int64]string{59: "287082", 1111111109: "081804", 20000000000: "353130"} {
		if got := totp(secret, sec/totpPeriod); got != want {
			t.Errorf("at %d: %s, want %s", sec, got, want)
		}
	}
}

func (e *env) post(path, body string) (int, string) {
	e.t.Helper()
	resp, b := e.do("POST", e.con+path, strings.NewReader(body), "Origin", e.base)
	e.setToken(b)
	return resp.StatusCode, strings.TrimSpace(b)
}

func TestAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	initial, err := ResetAccount(e.db)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want int, path, body string) string {
		t.Helper()
		got, b := e.post(path, body)
		if got != want {
			t.Fatalf("%s %s: %d %s, want %d", path, body, got, b, want)
		}
		return b
	}
	me := func() (m struct{ AskChangePassword, TOTP bool }) {
		_, b := e.get(e.con + "/api/me")
		json.Unmarshal([]byte(b), &m)
		return m
	}

	// The initial login is asked for a new password each time, but may skip it.
	expect(200, "/api/login", `{"username":"admin","password":"`+initial+`"}`)
	expect(204, "/api/account/password/skip", `{}`)
	if resp, _ := e.get(e.con + "/api/clusters"); me().AskChangePassword || resp.StatusCode != 200 {
		t.Error("cannot continue after skipping")
	}
	expect(204, "/api/logout", ``)
	expect(200, "/api/login", `{"username":"admin","password":"`+initial+`"}`)
	if !me().AskChangePassword {
		t.Error("initial password not flagged")
	}
	for _, p := range []string{"/api/clusters", "/api/recordings", "/api/terminal?cluster=office&service=local"} {
		if resp, _ := e.get(e.con + p); resp.StatusCode != 401 {
			t.Errorf("%s with the initial password: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := e.get(e.con + "/open/office/app"); resp.Request.URL.Path != "/@hopgate/" {
		t.Errorf("opened a service with the initial password: %s", resp.Request.URL)
	}
	expect(400, "/api/account/password", `{"password":"wrong","newPassword":"long-enough-1"}`)
	expect(400, "/api/account/password", `{"password":"`+initial+`","newPassword":"short"}`)
	expect(204, "/api/account/password", `{"password":"`+initial+`","newPassword":"long-enough-1"}`)
	if resp, _ := e.get(e.con + "/api/clusters"); me().AskChangePassword || resp.StatusCode != 200 {
		t.Error("still locked after changing the password")
	}

	// 2FA is off until a code has been confirmed.
	var setup struct{ Secret, URI string }
	json.Unmarshal([]byte(expect(200, "/api/account/totp/setup", `{}`)), &setup)
	if !strings.HasPrefix(setup.URI, "otpauth://totp/") || !strings.Contains(setup.URI, setup.Secret) {
		t.Errorf("uri %q", setup.URI)
	}
	code := func(offset int64) string { return totp(setup.Secret, time.Now().Unix()/totpPeriod+offset) }
	expect(400, "/api/account/totp/enable", `{"password":"long-enough-1","code":"abcdef"}`)
	if me().TOTP {
		t.Fatal("enabled without a valid code")
	}
	used := code(-1)
	expect(204, "/api/account/totp/enable", `{"password":"long-enough-1","code":"`+used+`"}`)
	expect(204, "/api/logout", ``)
	login := func(code string) string {
		return `{"username":"admin","password":"long-enough-1","code":"` + code + `"}`
	}
	expect(202, "/api/login", login(""))
	if resp, _ := e.get(e.con + "/api/me"); resp.StatusCode != 401 {
		t.Error("logged in without a code")
	}
	expect(401, "/api/login", login(used)) // codes work once
	expect(200, "/api/login", login(code(0)))
	expect(204, "/api/account/totp/disable", `{"password":"long-enough-1","code":"`+code(1)+`"}`)
	if me().TOTP {
		t.Error("2FA still on")
	}
}

func TestRecording(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := e.term(ctx, "managed")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":100,"rows":30}`))
	list := func() (l []recordingInfo) {
		_, b := e.get(e.con + "/api/recordings")
		if err := json.Unmarshal([]byte(b), &l); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		return l
	}
	waitFor(t, func() bool { l := list(); return len(l) == 1 && l[0].Live })
	c.Write(ctx, websocket.MessageBinary, []byte("录像"))
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`))
	c.Write(ctx, websocket.MessageBinary, []byte("\x04"))
	for {
		if _, _, err := c.Read(ctx); err != nil {
			break
		}
	}
	waitFor(t, func() bool { l := list(); return !l[0].Live && l[0].End != nil })
	r := list()[0]
	if r.User != "admin" || r.Cluster != "office" || r.Service != "managed" {
		t.Errorf("info %+v", r)
	}
	_, cast := e.get(e.con + "/api/recordings/" + r.ID)
	lines := strings.Split(strings.TrimSpace(cast), "\n")
	var header struct{ Version, Width, Height int }
	if json.Unmarshal([]byte(lines[0]), &header); header.Version != 2 || header.Width != 100 || header.Height != 30 {
		t.Errorf("header %s", lines[0])
	}
	if !strings.Contains(cast, "录像") || !strings.Contains(cast, `"r","120x40"`) {
		t.Errorf("cast %s", cast)
	}
	if st, err := os.Stat(e.dataDir + "/recordings/" + r.ID + ".cast"); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v %v", st, err)
	}
	if resp, _ := e.get(e.con + "/api/recordings/..%2f..%2faccount"); resp.StatusCode != 404 {
		t.Errorf("traversal: %d", resp.StatusCode)
	}
}

func TestRecorderSplitCharacters(t *testing.T) {
	store, err := openRecordings(t.TempDir(), 90, 10, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.start(recordingInfo{User: "u"}, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []byte("a你好😀\xff!") {
		if err := rec.output([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	rec.close()
	b, _ := os.ReadFile(store.path(rec.info.ID, ".cast"))
	var got string
	for _, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n"))[1:] {
		var ev []any
		if err := json.Unmarshal(l, &ev); err != nil {
			t.Fatal(err)
		}
		got += ev[2].(string)
	}
	if got != "a你好😀\ufffd!" {
		t.Errorf("got %q", got)
	}
}

// newProvider runs the OpenID provider library that the cloud backend uses.
func newProvider(t *testing.T, redirect string, user *atomic.Pointer[op.AuthenticationResult]) *httptest.Server {
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p, err := op.NewProvider(op.Config{
		Issuer: srv.URL + "/api/oidc", SigningKey: key,
		Clients: []op.Client{{ID: "hopgate", Secret: "s3cret+/%", RedirectURIs: []string{redirect}, AllowedScopes: []string{"roles", "profile"}}},
		Authenticate: func(*http.Request) (op.AuthenticationResult, error) {
			if u := user.Load(); u != nil {
				return *u, nil
			}
			return op.AuthenticationResult{}, op.ErrLoginRequired
		},
		UserInfo: func(_ context.Context, g op.AccessGrant) (idp.UserInfo, error) {
			return idp.UserInfo{Subject: g.Subject, PreferredUsername: "name-of-" + g.Subject}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range p.Routes() {
		mux.Handle(r.Method+" "+r.Path, r.Handler)
	}
	return srv
}

func TestOIDC(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	var user atomic.Pointer[op.AuthenticationResult]
	idpSrv := newProvider(t, e.con+"/api/oidc/callback", &user)

	cfg := &config.Config{Name: "ui", DataDir: t.TempDir(), HTTP: &config.HTTP{
		Listener: config.Listener{Address: "x"}, PublicURL: e.base, DisablePasswordLogin: true,
		OIDC: &config.OIDC{Issuer: idpSrv.URL + "/api/oidc", ClientID: "hopgate", ClientSecret: "s3cret+/%",
			Scopes: []string{"profile", "roles"}, RoleMapping: map[string]string{"admin": "viewer"}},
	}}
	cfg.Connect = []config.Connect{{Name: "x", Address: "x:1", Token: config.JoinToken(token, strings.Repeat("0", 64))}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, openDB(t, cfg.DataDir), e.ui, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.oidc.Load().client = idpSrv.Client()
	e.handler.Store(s)
	loginError := func(resp *http.Response) string { return resp.Request.URL.Query().Get("login_error") }

	if code, _ := e.post("/api/login", `{"username":"admin","password":"admin"}`); code != 403 {
		t.Errorf("password login: %d", code)
	}
	start := e.con + "/api/oidc/login?next=" + url.QueryEscape("/@hopgate/x?x=1")
	if resp, _ := e.get(start); loginError(resp) != "login_required" {
		t.Errorf("signed out at provider: ended at %s", resp.Request.URL)
	}
	user.Store(&op.AuthenticationResult{Subject: "7", Roles: []string{"viewer"}})
	if resp, _ := e.get(start); loginError(resp) != "denied" {
		t.Errorf("wrong role: ended at %s", resp.Request.URL)
	}
	user.Store(&op.AuthenticationResult{Subject: "42", Roles: []string{"admin"}})
	resp, body := e.do("GET", start, nil, "Accept", "text/html")
	if m := regexp.MustCompile(`name="token" content="(\w+)"`).FindStringSubmatch(body); m != nil {
		e.token = m[1]
	}
	if resp.Request.URL.String() != e.con+"/x?x=1" {
		t.Errorf("ended at %s", resp.Request.URL)
	}
	_, body = e.get(e.con + "/api/me")
	if m := decodeAny(t, body); m["username"] != "name-of-42" || m["method"] != "oidc" {
		t.Errorf("me: %s", body)
	}
	if resp, _ := e.get(e.con + "/api/clusters"); resp.StatusCode != 200 {
		t.Errorf("clusters: %d", resp.StatusCode)
	}
	s.auth.mu.Lock()
	for _, sess := range s.auth.sessions {
		if sess.account != "oidc:"+idpSrv.URL+"/api/oidc 42" || strings.Join(sess.roles, " ") != "viewer" || sess.admin {
			t.Errorf("session %+v", sess)
		}
	}
	s.auth.mu.Unlock()

	// A callback that this browser didn't start must not log it in.
	e.post("/api/logout", "")
	e.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, _ = e.get(start)
	auth, _ := url.Parse(resp.Header.Get("Location"))
	if q := auth.Query(); q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" {
		t.Errorf("authorization request %s", auth)
	}
	e.client.CheckRedirect = nil
	if resp, _ := e.get(e.con + "/api/oidc/callback?code=x&state=other"); loginError(resp) != "expired" {
		t.Errorf("foreign state: ended at %s", resp.Request.URL)
	}
	if resp, _ := e.get(e.con + "/api/oidc/callback?code=x&state=" + auth.Query().Get("state")); loginError(resp) != "expired" {
		t.Errorf("state survived a failed attempt: %s", resp.Request.URL)
	}
}

func decodeAny(t *testing.T, s string) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v in %q", err, s)
	}
	return m
}

func TestAllowed(t *testing.T) {
	o := &oidcLogin{cfg: &config.OIDC{RoleMapping: map[string]string{"admin": "viewer", "ops": "admin"}}}
	for _, c := range []struct {
		id   identity
		want bool
	}{
		{identity{subject: "1"}, false},
		{identity{subject: "1", roles: []string{"viewer"}}, false},
		{identity{subject: "1", roles: []string{"viewer", "admin"}}, true},
		{identity{subject: "1", roles: []string{"ops"}}, true},
	} {
		if got := o.allowed(c.id); got != c.want {
			t.Errorf("%+v: %v", c.id, got)
		}
	}
}
