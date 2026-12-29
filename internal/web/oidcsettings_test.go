package web

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itmisx/oidc/op"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

func TestOIDCSettings(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s := e.handler.Load()
	var who atomic.Pointer[op.AuthenticationResult]
	idp := newProvider(t, e.con+"/api/oidc/callback", &who)
	s.oidcClient = idp.Client()
	e.login()

	form := func(change func(f *oidcForm)) string {
		f := oidcForm{Enabled: true, Issuer: idp.URL + "/api/oidc", ClientID: "hopgate", ClientSecret: "s3cret+/%",
			Scopes: []string{"profile", "roles"}, RoleMapping: []mapping{{"staff", "viewer"}, {"boss", "admin"}, {"dev", "editor"}, {"", " "}}, Password: "secret-password"}
		if change != nil {
			change(&f)
		}
		b, _ := json.Marshal(f)
		return string(b)
	}
	put := func(want int, change func(f *oidcForm)) string {
		t.Helper()
		return e.manage(want, "PUT", "/api/oidc", form(change))
	}
	sso := e.browser()
	login := func(subject string, roles ...string) string {
		t.Helper()
		who.Store(&op.AuthenticationResult{Subject: subject, Roles: roles})
		resp, body := sso.get(sso.con + "/api/oidc/login")
		if m := regexp.MustCompile(`name="token" content="(\w+)"`).FindStringSubmatch(body); m != nil {
			sso.token = m[1]
		}
		return resp.Request.URL.Query().Get("login_error")
	}
	if login("1", "staff") != "unavailable" {
		t.Error("login before it is set up")
	}

	e.manage(400, "POST", "/api/oidc/test", `{"issuer":"http://sso.example.com"}`)
	e.manage(400, "POST", "/api/oidc/test", `{"issuer":"`+idp.URL+`/wrong"}`)
	e.manage(200, "POST", "/api/oidc/test", `{"issuer":"`+idp.URL+`/api/oidc"}`)
	for name, change := range map[string]func(f *oidcForm){
		"password": func(f *oidcForm) { f.Password = "wrong" },
		"nobody":   func(f *oidcForm) { f.RoleMapping = nil },
		"secret":   func(f *oidcForm) { f.ClientSecret = "" },
		"client":   func(f *oidcForm) { f.ClientID = "" },
		"issuer":   func(f *oidcForm) { f.Issuer = idp.URL + "/wrong" },
		"half":     func(f *oidcForm) { f.RoleMapping = []mapping{{"dev", ""}} },
		"twice":    func(f *oidcForm) { f.RoleMapping = []mapping{{"dev", "editor"}, {" dev", "viewer"}} },
		"no role":  func(f *oidcForm) { f.RoleMapping = []mapping{{"dev", "gone"}} },
	} {
		if put(400, change); s.oidc.Load() != nil {
			t.Fatalf("%s: saved", name)
		}
	}
	if ev := e.events()[0]; ev.Action != auditOIDC && e.events()[1].Action != auditOIDC {
		t.Errorf("a wrong password is not in the log: %+v", ev)
	}
	put(200, nil)
	if _, b := e.get(e.con + "/api/login"); !strings.Contains(b, "单点登录") {
		t.Errorf("login page: %s", b)
	}
	if _, b := e.get(e.con + "/api/oidc"); strings.Contains(b, "s3cret") || !strings.Contains(b, `"hasSecret":true`) || !strings.Contains(b, e.con+"/api/oidc/callback") {
		t.Errorf("settings: %s", b)
	}
	if login("1") != "denied" || login("1", "viewer", "admin") != "denied" || login("1", "staff") != "" || login("2", "boss") != "" {
		t.Error("who may log in")
	}
	if !slices.ContainsFunc(e.events(), func(ev auditEvent) bool {
		return ev.Action == auditLoginFailed && strings.HasSuffix(ev.Detail, "：viewer、admin")
	}) {
		t.Error("the roles of somebody refused are not in the log")
	}

	// An administrator by single sign-on has no password to confirm with.
	if resp, _ := sso.get(sso.con + "/api/oidc"); resp.StatusCode != 200 {
		t.Error("cannot look at it")
	}
	sso.manage(400, "PUT", "/api/oidc", form(nil))
	if login("1", "staff"); sso.loggedOut() {
		t.Fatal("login")
	}
	sso.manage(403, "PUT", "/api/oidc", form(nil))
	sso.manage(403, "POST", "/api/oidc/test", form(nil))
	if resp, _ := sso.get(sso.con + "/api/oidc"); resp.StatusCode != 403 {
		t.Error("shown to users")
	}

	// Roles at the provider give permissions only if they are mapped.
	e.manage(200, "POST", "/api/roles", `{"name":"auditor","permissions":["audit.view"]}`)
	put(200, func(f *oidcForm) { f.RoleMapping = append(f.RoleMapping, mapping{"审计组", "auditor"}) })
	for _, c := range []struct {
		roles           []string
		services, audit int
	}{
		{[]string{"editor", "auditor"}, 403, 403},
		{[]string{"dev"}, 200, 403},
		{[]string{"审计组"}, 403, 200},
		{[]string{"审计组", "dev"}, 200, 200},
		{nil, 403, 403},
	} {
		if login("3", append(c.roles, "staff")...) != "" {
			t.Fatalf("%q: login", c.roles)
		}
		if resp, _ := sso.get(sso.con + "/api/roles"); resp.StatusCode != c.services {
			t.Errorf("%q: manage services: %d", c.roles, resp.StatusCode)
		}
		if resp, _ := sso.get(sso.con + "/api/audit"); resp.StatusCode != c.audit {
			t.Errorf("%q: audit log: %d", c.roles, resp.StatusCode)
		}
	}
	login("3", "staff", "审计组")
	if u := e.users()["name-of-3"]; !slices.Equal(u.MappedRoles, []string{"auditor", "viewer"}) || len(u.Roles) != 0 {
		t.Errorf("listed as %+v", u)
	}
	e.manage(400, "DELETE", "/api/roles?name=auditor", "{}")
	e.manage(200, "PUT", "/api/roles", `{"name":"auditor","permissions":["audit.view","web.use"]}`)
	if !sso.loggedOut() {
		t.Error("the permissions of a mapped role have changed")
	}
	put(200, nil)
	if u := e.users()["name-of-3"]; len(u.MappedRoles) != 0 {
		t.Errorf("still mapped: %+v", u)
	}
	e.manage(200, "DELETE", "/api/roles?name=auditor", "{}")

	// A name that is not mapped does not open services meant for a role here.
	if err := e.remote.AddService(config.Service{Name: "secret", Type: "web", Target: e.plain.URL, AllowedRoles: []string{"editor"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.ui.Service("office", "secret") != nil })
	if login("4", "staff", "editor"); sso.sees("secret") {
		t.Error("a role of the same name at the provider counts")
	}
	if login("4", "staff", "dev"); !sso.sees("secret") {
		t.Error("a mapped role does not count")
	}

	// Roles that somebody has lost are gone in other browsers, too.
	first := sso
	isAdmin := func(b *env) bool { resp, _ := b.get(b.con + "/api/users"); return resp.StatusCode == 200 }
	login("5", "boss")
	sso = e.browser()
	if login("5", "boss"); !isAdmin(first) || !isAdmin(sso) {
		t.Error("the same roles again end the other session")
	}
	if login("5", "staff"); !first.loggedOut() || sso.loggedOut() || isAdmin(sso) {
		t.Error("still an administrator elsewhere")
	}
	first, sso = sso, e.browser()
	if login("5") != "denied" || !first.loggedOut() {
		t.Error("still logged in although refused")
	}
	if u := e.users()["name-of-5"]; len(u.MappedRoles)+len(u.OIDCRoles) != 0 {
		t.Errorf("refused, but listed as %+v", u)
	}

	// The secret is kept, but only for where it belongs.
	other := newProvider(t, e.con+"/api/oidc/callback", &who)
	s.oidcClient.Transport.(interface{ CloseIdleConnections() }).CloseIdleConnections()
	if msg := put(400, func(f *oidcForm) { f.ClientSecret, f.Issuer = "", other.URL+"/api/oidc" }); !strings.Contains(msg, "密钥") {
		t.Errorf("another address with the old secret: %s", msg)
	}
	put(200, func(f *oidcForm) { f.ClientSecret, f.RoleMapping = "", []mapping{{"staff", "viewer"}} })
	if !sso.loggedOut() || e.loggedOut() {
		t.Error("only users of single sign-on have to log in again")
	}
	if login("2", "staff", "boss") != "" {
		t.Error("secret lost")
	}
	if resp, _ := sso.get(sso.con + "/api/oidc"); resp.StatusCode != 403 {
		t.Error("still an administrator")
	}

	// It survives a restart.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{Name: "ui", DataDir: e.dataDir, HTTP: &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: e.base}}
	again, err := New(cfg, e.db, e.ui, log)
	if err != nil || again.oidcIssuer() != idp.URL+"/api/oidc" || again.oidc.Load().cfg.ClientSecret != "s3cret+/%" {
		t.Errorf("after a restart: %v", err)
	}
	if b, err := e.db.Get(store.OIDC); err != nil || b == nil {
		t.Errorf("not saved: %v", err)
	}
	// Who could log in before there was a mapping still can.
	now, _ := e.db.Get(store.OIDC)
	var old map[string]any
	json.Unmarshal(now, &old)
	delete(old, "role_mapping")
	old["allowed_roles"] = []string{"staff"}
	b, _ := json.Marshal(old)
	e.db.Put(store.OIDC, b)
	if again, err = New(cfg, e.db, e.ui, log); err != nil || again.oidc.Load().cfg.RoleMapping["staff"] != "viewer" {
		t.Errorf("old settings: %v", err)
	}
	// Settings that no longer work must not keep us from starting.
	delete(old, "allowed_roles")
	b, _ = json.Marshal(old)
	e.db.Put(store.OIDC, b)
	if again, err = New(cfg, e.db, e.ui, log); err != nil || again.oidc.Load() != nil {
		t.Errorf("settings that let nobody in: %v", err)
	}
	e.db.Put(store.OIDC, now)

	// The config file wins and cannot be changed.
	cfg.HTTP.OIDC = &config.OIDC{Issuer: "https://fixed.example", ClientID: "x", AllowAll: true}
	if again, err = New(cfg, e.db, e.ui, log); err != nil || again.oidcIssuer() != "https://fixed.example" {
		t.Fatal("config file", err)
	}
	e.handler.Store(again)
	e.login()
	e.manage(400, "PUT", "/api/oidc", form(func(f *oidcForm) { f.Enabled = false }))
	e.handler.Store(s)
	e.login()

	// With 2FA, the password is not enough.
	secret := newTOTPSecret()
	s.users.changeUser(firstAccount, func(_ *userState, u *user) error { u.TOTPSecret = secret; return nil })
	off := func(f *oidcForm) { f.Enabled = false }
	put(400, off)
	put(200, func(f *oidcForm) { off(f); f.Code = totp(secret, time.Now().Unix()/totpPeriod) })
	if s.oidc.Load() != nil || !sso.loggedOut() || login("2", "staff") != "unavailable" {
		t.Error("still on")
	}
	for _, ev := range e.events() {
		if strings.Contains(ev.Detail+ev.Result, "s3cret") {
			t.Error("secret in the log")
		}
	}
}

type countTransport struct{ n atomic.Int32 }

func (c *countTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("down")
}

// The state is only known to the browser, so anybody can make one up.
func TestOIDCCallbackLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	s, asked := e.handler.Load(), &countTransport{}
	s.oidcClient = &http.Client{Transport: asked}
	s.oidc.Store(s.newOIDC(&config.OIDC{Issuer: "https://sso.example.com", ClientID: "x", AllowAll: true}))
	b, _ := json.Marshal(oidcState{State: "x"})
	w := httptest.NewRecorder()
	s.setCookie(w, oidcCookie, base64.RawURLEncoding.EncodeToString(b), 60)
	for range 60 {
		r := httptest.NewRequest("GET", "/api/oidc/callback?code=y&state=x", nil)
		r.AddCookie(w.Result().Cookies()[0])
		s.handleOIDCCallback(httptest.NewRecorder(), r)
	}
	if n := asked.n.Load(); n < 30 || n > 40 {
		t.Errorf("asked the provider %d times", n)
	}
}
