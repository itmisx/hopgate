package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
)

// A page with the same opener policy as the console could take the token out of
// a console window that it opens.
func TestOpenerPolicy(t *testing.T) {
	t.Parallel()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["cross-origin-opener-policy"] = []string{"same-origin"}
		w.Header().Add("Cross-Origin-Opener-Policy", "same-origin")
		io.WriteString(w, "page")
	}))
	defer page.Close()
	e := newEnv(t, false)
	if err := e.ui.AddService(config.Service{Name: "page", Type: "web", Target: page.URL}); err != nil {
		t.Fatal(err)
	}
	e.login()
	resp, body := e.get(e.con + "/open/ui/page")
	if body != "page" || len(resp.Header.Values("Cross-Origin-Opener-Policy")) != 0 {
		t.Errorf("%q %v", body, resp.Header)
	}
}

func TestShellIsForAdministrators(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	for _, s := range []config.Service{{Name: "host", Type: "shell"}, {Name: "host-ops", Type: "shell", AllowedRoles: []string{"editor"}}} {
		if err := e.ui.AddService(s); err != nil {
			t.Fatal(err)
		}
	}
	e.login()
	editor, viewer := e.person("eddi", "editor"), e.person("vera", "viewer")
	// "local" is in the config file of another cluster.
	for name, want := range map[string][3]bool{"host": {true, false, false}, "local": {true, false, false}, "host-ops": {true, true, false}, "managed": {true, true, true}} {
		if got := [3]bool{e.uses(name), editor.uses(name), viewer.uses(name)}; got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	// A role of that name from single sign-on makes nobody an administrator.
	sess := &session{roles: []string{adminRole}, permissions: usage}
	if sess.mayUse(e.ui.Service("ui", "host")) {
		t.Error("shell for a role of the provider")
	}
}

// uses tells whether the user may use a service, not only manage it.
func (e *env) uses(service string) bool {
	e.t.Helper()
	var clusters []clusterJSON
	json.Unmarshal([]byte(e.status(200, "GET", "/api/clusters", "")), &clusters)
	for _, c := range clusters {
		for _, s := range c.Services {
			if s.Name == service {
				return s.Usable
			}
		}
	}
	return false
}

// Users don't share connections to a web service: its cluster logs who opened
// them, and with NTLM they are what is logged in.
func TestConnectionsOfUsers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	remotes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.RemoteAddr) }))
	t.Cleanup(remotes.Close)
	if err := e.remote.AddService(config.Service{Name: "remotes", Type: "web", Target: remotes.URL}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.ui.Service("office", "remotes") != nil })
	amy, bob := e.person("amy", "viewer"), e.person("bob", "viewer")
	get := func(e *env) string {
		_, body := e.get(e.con + "/open/office/remotes")
		return body
	}
	first := get(amy)
	if first == "" || get(amy) != first {
		t.Errorf("amy's connection is not kept: %q", first)
	}
	if get(bob) == first {
		t.Error("bob uses amy's connection")
	}
}

func TestWithoutRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	nobody := e.person("nora")
	if me := nobody.status(200, "GET", "/api/me", ""); !strings.Contains(me, `"permissions":["web.use","files.read","sql.read","k8s.read"]`) {
		t.Errorf("me: %s", me)
	}
	// It is the viewer's role, which can be changed.
	e.manage(200, "PUT", "/api/roles", `{"name":"viewer","permissions":["web.use"]}`)
	if !nobody.loggedOut() {
		t.Error("still has the old permissions")
	}
	e.manage(200, "POST", "/api/roles", `{"name":"sql","permissions":["sql.read"]}`)
	e.person("sam", "sql")
	e.manage(400, "DELETE", "/api/roles?name=sql", `{}`) // sam could then use web services
}

// Whoever manages clusters must not hand out this one.
func TestJoinIsForAdministrators(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.ui.Run(ctx)
	e.login()
	e.manage(200, "POST", "/api/roles", `{"name":"net","permissions":["clusters.manage"]}`)
	nina := e.person("nina", "net")

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	other, err := cluster.New(&config.Config{Name: "other", DataDir: t.TempDir(), Listen: &config.Listener{Address: lis.Addr().String()}}, openDB(t, t.TempDir()), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	gs := other.NewGRPCServer()
	go gs.Serve(lis)
	defer gs.Stop()
	token, _ := other.NewJoinToken()
	join := fmt.Sprintf(`{"address":%q,"token":%q}`, lis.Addr().String(), token)
	nina.status(403, "POST", "/api/clusters", join)
	const confirmed = `,"password":"secret-password"}`
	nina.status(200, "POST", "/api/join-tokens", `{}`)
	e.manage(200, "POST", "/api/clusters", strings.TrimSuffix(join, "}")+confirmed)

	// She may close it, but not open it again.
	nina.status(200, "PUT", "/api/clusters/other/out", `{"enabled":false}`)
	nina.status(400, "PUT", "/api/clusters/other/out", `{"enabled":true}`)
	nina.status(400, "PUT", "/api/clusters/other/out", `{"allowManage":true}`)
	e.manage(200, "PUT", "/api/clusters/other/out", `{"enabled":true`+confirmed)
	e.manage(200, "PUT", "/api/clusters/other/out", `{"allowManage":true`+confirmed)
	nina.status(200, "PUT", "/api/clusters/other/out", `{"allowManage":false}`)
	nina.status(200, "DELETE", "/api/clusters/other/out", `{}`)
}

func TestConfirm(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	const right, wrong = `"password":"secret-password"`, `"password":"wrong"`
	e.manage(200, "POST", "/api/users", `{"name":"li"}`)
	at := func(p string) string { return p + "?id=" + url.QueryEscape(e.users()["li"].ID) }
	for _, r := range [][3]string{
		{"POST", "/api/users", `"name":"eve","admin":true`}, {"PUT", at("/api/users"), `"admin":true`},
		{"POST", at("/api/users/password"), `"name":""`}, {"DELETE", at("/api/users/totp"), `"name":""`},
	} {
		e.manage(400, r[0], r[1], `{`+r[2]+`}`)
		e.manage(400, r[0], r[1], `{`+r[2]+`,`+wrong+`}`)
	}
	if u := e.users(); u["li"].Admin || len(u) != 2 {
		t.Errorf("changed without confirmation: %v", u)
	}
	failed := 0
	for _, ev := range e.events() {
		if ev.Failed && strings.Contains(ev.Result, "密码错误") {
			failed++
		}
	}
	if failed != 8 {
		t.Errorf("%d failures in the log", failed)
	}
	e.manage(200, "PUT", at("/api/users"), `{"admin":true,`+right+`}`)
	e.manage(200, "PUT", at("/api/users"), `{"admin":true,"roles":["viewer"]}`) // is one already

	// Users of single sign-on have no password here.
	s := e.handler.Load()
	sess := &session{method: methodOIDC}
	for age, ok := range map[time.Duration]bool{time.Minute: true, time.Hour: false} {
		sess.end = time.Now().Add(s.auth.longest(sess) - age)
		if err := s.confirm(nil, sess, "", "", auditEvent{}); (err == nil) != ok {
			t.Errorf("after %v: %v", age, err)
		}
	}
}

func from(addr string, header ...string) *http.Request {
	r := httptest.NewRequest("POST", "http://localhost:8080/", nil)
	r.RemoteAddr = net.JoinHostPort(addr, "1234")
	for i := 0; i < len(header); i += 2 {
		r.Header.Add(header[i], header[i+1])
	}
	return r
}

func TestLoginLimits(t *testing.T) {
	t.Parallel()
	count := func(f func(i int) bool) (n int) {
		for i := range 100 {
			if f(i) {
				n++
			}
		}
		return n
	}
	a := newAuth()
	// All addresses of an IPv6 network are one, those of IPv4 are not.
	if n := count(func(i int) bool { return a.allow(from(fmt.Sprintf("2001:db8:1:2::%x", i))) }); n != 20 {
		t.Errorf("one IPv6 network: %d", n)
	}
	if n := count(func(i int) bool { return a.allow(from(fmt.Sprintf("2001:db8:1:%x::1", i+3))) }); n != 100 {
		t.Errorf("many IPv6 networks: %d", n)
	}
	if !a.allow(from("::ffff:192.0.2.1")) || a.limits["from 192.0.2.1"] == nil {
		t.Error("IPv4 in IPv6")
	}
	// Many addresses guess the password of one user, who is not locked out.
	a.remember(from("192.0.2.200"), "Admin")
	name := func(i int) string { return []string{"admin", "ADMIN"}[i%2] }
	if n := count(func(i int) bool { return a.allowName(from(fmt.Sprintf("192.0.2.%d", i)), name(i)) }); n != 30 {
		t.Errorf("one name: %d", n)
	}
	if !a.allowName(from("192.0.2.200"), "admin") || !a.allowName(from("192.0.2.1"), "li") {
		t.Error("the limit is for others, too")
	}
	// The long s is another way to write an s.
	if limitName("Sas") != limitName("\u017fA\u017f") || limitName("a") == limitName("b") {
		t.Error("names")
	}
	// Neither do many addresses help with a stolen login.
	if n := count(func(i int) bool { return a.allowConfirm(from(fmt.Sprintf("198.51.100.%d", i)), "u1") }); n != 30 {
		t.Errorf("one account: %d", n)
	}
	if !a.allowConfirm(from("198.51.100.1"), "u2") {
		t.Error("another account")
	}
}

// A password replaced on the command line ends the logins with the old one.
func TestReplacedPassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	s := e.handler.Load()
	status := func() int { resp, _ := e.get(e.con + "/api/clusters"); return resp.StatusCode }
	s.endReplaced()
	if got := status(); got != 200 {
		t.Fatalf("nothing has changed: %d", got)
	}
	password, err := ResetAccount(e.db)
	if err != nil {
		t.Fatal(err)
	}
	s.endReplaced()
	if got := status(); got != 401 {
		t.Errorf("old login: %d", got)
	}
	if got := e.loginAs("admin", password); got != 200 {
		t.Errorf("new password: %d", got)
	}
	s.endReplaced()
	if got, _ := e.get(e.con + "/api/me"); got.StatusCode != 200 {
		t.Errorf("new login: %d", got.StatusCode)
	}
}

// A login with the old password cannot slip in while it is being changed.
func TestChangePasswordRace(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	password, err := ResetAccount(e.db)
	if err != nil {
		t.Fatal(err)
	}
	if e.loginAs("admin", password) != 200 {
		t.Fatal("login")
	}
	var others []*env
	var wg sync.WaitGroup
	for range 6 {
		o := e.browser()
		others = append(others, o)
		wg.Go(func() { o.loginAs("admin", password) })
	}
	code, body := e.post("/api/account/password", `{"password":"`+password+`","newPassword":"long-enough-1"}`)
	wg.Wait()
	if code != 204 {
		t.Fatal(code, body)
	}
	for _, o := range others {
		if resp, _ := o.get(o.con + "/api/me"); resp.StatusCode != 401 {
			t.Errorf("logged in with the old password: %d", resp.StatusCode)
		}
	}
	if resp, _ := e.get(e.con + "/api/me"); resp.StatusCode != 200 {
		t.Errorf("own login: %d", resp.StatusCode)
	}
	e.post("/api/account/password", `{"password":"wrong","newPassword":"long-enough-2"}`)
	if ev := e.events()[0]; !ev.Failed || ev.Action != auditPassword {
		t.Errorf("a wrong password is not logged: %+v", ev)
	}
}

// A fresh installation has a random password, which only its log tells. One that
// still has the password that everybody knows gets a new one, too.
func TestInitialPassword(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := openDB(t, dir)
	start := func() (log string) {
		t.Helper()
		var b strings.Builder
		l := slog.New(slog.NewTextHandler(&b, nil))
		cfg := &config.Config{Name: "new", DataDir: dir, HTTP: &config.HTTP{PublicURL: "http://localhost:8080"}}
		c, err := cluster.New(cfg, db, l)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(cfg, db, c, l); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	find := regexp.MustCompile(`username=admin password=([A-Z2-7]{16})\b`)
	us := &users{db: db, codes: map[string]*codeUse{}}
	first := find.FindStringSubmatch(start())
	if first == nil {
		t.Fatal("no password in the log")
	}
	if u, err := us.login("admin", first[1], ""); err != nil || !u.IsInitial || !u.Admin {
		t.Errorf("%+v %v", u, err)
	}
	if _, err := us.login("admin", formerPassword, ""); err == nil {
		t.Error("the former password works")
	}
	if log := start(); strings.Contains(log, "password=") {
		t.Errorf("told again: %s", log)
	}

	hash, _ := bcrypt.GenerateFromPassword([]byte(formerPassword), bcryptCost)
	us.changeUser(firstAccount, func(_ *userState, u *user) error {
		u.PasswordHash, u.IsInitial, u.TOTPSecret, u.Disabled = string(hash), false, "ABC", true
		return nil
	})
	second := find.FindStringSubmatch(start())
	if second == nil || second[1] == first[1] {
		t.Fatalf("%v after %v", second, first)
	}
	u, err := us.get(firstAccount)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(second[1])) != nil || !u.IsInitial || u.TOTPSecret != "ABC" || !u.Disabled {
		t.Errorf("%+v %v", u, err)
	}
}

// Whoever manages services must not open those that are for others.
func TestManagersKeepRoles(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	e.manage(200, "POST", "/api/services", `{"name":"secret","type":"ssh","target":"host:22","auth":"password","username":"root","password":"x","allowedRoles":["ops"]}`)
	e.manage(200, "POST", "/api/services", `{"name":"ours","type":"web","target":"http://host","allowedRoles":["editor","ops"]}`)
	editor := e.person("eddi", "editor")

	secret := func(roles string) string {
		return `{"type":"ssh","target":"host:22","auth":"password","username":"root","allowedRoles":` + roles + `}`
	}
	editor.status(400, "PUT", "/api/services/secret", secret(`[]`))
	editor.status(400, "PUT", "/api/services/secret", secret(`["ops"]`))
	editor.status(400, "POST", "/api/services/secret/test", secret(`["ops"]`))
	editor.status(400, "DELETE", "/api/services/secret", `{}`)
	editor.status(400, "DELETE", "/api/host-keys/ui/secret", `{}`)
	editor.status(400, "PUT", "/api/services/ours", `{"type":"web","target":"http://host"}`)
	if s := e.ui.ManagedServices(); len(s["secret"].AllowedRoles) != 1 || len(s["ours"].AllowedRoles) != 2 {
		t.Errorf("%+v", s)
	}
	editor.status(200, "PUT", "/api/services/ours", `{"type":"web","target":"http://other","allowedRoles":["ops","editor"]}`)
	if b := editor.status(200, "GET", "/api/clusters", ""); strings.Contains(b, `"settings":{"name":"secret"`) || !strings.Contains(b, `"settings":{"name":"ours"`) {
		t.Errorf("%s", b)
	}
	e.manage(200, "PUT", "/api/services/secret", secret(`[]`))
	editor.status(200, "DELETE", "/api/services/secret", `{}`)
}

// Nor may they reach what only listens on this machine.
func TestManagersStayOffThisMachine(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	editor := e.person("eddi", "editor")
	opens := func(name string) int {
		res, _ := e.get(e.con + "/open/ui/" + name)
		return res.StatusCode
	}
	target := func(name string) string { return `{"name":"` + name + `","type":"web","target":"` + e.plain.URL + `"}` }
	if b := editor.status(400, "POST", "/api/services/test", target("x")); !strings.Contains(b, "admin") {
		t.Error(b)
	}
	editor.status(200, "POST", "/api/services", target("mine"))
	e.manage(200, "POST", "/api/services", target("theirs"))
	if opens("mine") != 502 || opens("theirs") != 200 {
		t.Error("who added it makes no difference")
	}
	// Editing the rest changes nothing, whoever does it.
	editor.status(200, "PUT", "/api/services/theirs", target("theirs"))
	e.manage(200, "PUT", "/api/services/mine", target("mine"))
	if opens("mine") != 502 || opens("theirs") != 200 {
		t.Error("changed by an edit")
	}
	editor.status(200, "PUT", "/api/services/theirs", `{"type":"web","target":"`+strings.Replace(e.plain.URL, "127.0.0.1", "localhost", 1)+`"}`)
	if opens("theirs") != 502 {
		t.Error("by name")
	}
}

// A stolen login must not be enough to leave a way back in.
func TestConfirmOpening(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.ui.Run(ctx)
	e.login()
	lis := listen(t)
	other, err := cluster.New(&config.Config{Name: "other", DataDir: t.TempDir(), Listen: &config.Listener{Address: lis.Addr().String()}}, openDB(t, t.TempDir()), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	gs := other.NewGRPCServer()
	go gs.Serve(lis)
	defer gs.Stop()
	token, _ := other.NewJoinToken()
	const right, wrong = `"password":"secret-password"`, `"password":"wrong"`
	failed := 0
	for _, c := range []struct{ method, path, body, right, wrong string }{
		{"POST", "/api/services", `"name":"sh","type":"shell"`, `"confirm":{` + right + `}`, `"confirm":{` + wrong + `}`},
		{"PUT", "/api/services/sh", `"type":"shell","allowedRoles":["viewer"]`, `"confirm":{` + right + `}`, `"confirm":{` + wrong + `}`},
		{"POST", "/api/clusters", fmt.Sprintf(`"address":%q,"token":%q`, lis.Addr().String(), token), right, wrong},
		{"PUT", "/api/clusters/other/out", `"allowManage":true`, right, wrong},
		{"PUT", "/api/clusters/other/out", `"enabled":true`, right, wrong},
	} {
		for _, with := range []string{"", "," + c.wrong} {
			if b := e.manage(400, c.method, c.path, "{"+c.body+with+"}"); !strings.Contains(b, "密码错误") {
				t.Errorf("%s %s: %s", c.method, c.path, b)
			}
			failed++
		}
		e.manage(200, c.method, c.path, "{"+c.body+","+c.right+"}")
	}
	for _, ev := range e.events() {
		if ev.Failed && strings.Contains(ev.Result, "密码错误") {
			failed--
		}
	}
	if failed != 0 {
		t.Errorf("%d failures not in the log", failed)
	}
	// Closing takes nothing.
	e.manage(200, "PUT", "/api/clusters/other/out", `{"allowManage":false}`)
	e.manage(200, "PUT", "/api/clusters/other/out", `{"enabled":false}`)
}

// Pages of one service must not act in another as the user.
func TestSubdomainsAreIsolated(t *testing.T) {
	t.Parallel()
	e := newEnv(t, true)
	e.login()
	_, port, _ := net.SplitHostPort(e.uiAddr)
	origin := func(service string) string { return "http://" + service + "--office.tunnel.test:" + port }
	if res, _ := e.get(e.con + "/open/office/app"); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	app, sibling := origin("app"), origin("vhost")
	for _, c := range []struct {
		want   int
		method string
		header []string
	}{
		{200, "GET", nil},
		{200, "POST", []string{"Origin", app, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "cors"}},
		{200, "GET", []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}}, // a link
		{200, "GET", []string{"Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate"}},
		{403, "POST", []string{"Origin", sibling, "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "no-cors"}},
		{403, "POST", []string{"Origin", sibling, "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate"}}, // a form
		{403, "GET", []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "no-cors"}},                      // a script
		{403, "POST", []string{"Origin", "null", "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate"}},
		// On plain HTTP there is only the origin.
		{200, "POST", []string{"Origin", app}},
		{200, "POST", []string{"Origin", "null"}},
		{403, "POST", []string{"Origin", sibling}},
		{403, "GET", []string{"Origin", sibling, "Connection", "Upgrade", "Upgrade", "websocket"}},
		{403, "GET", []string{"Origin", "null", "Connection", "Upgrade", "Upgrade", "websocket"}},
	} {
		if res, b := e.do(c.method, app+"/x", strings.NewReader(""), c.header...); res.StatusCode != c.want {
			t.Errorf("%s %v: %d %s", c.method, c.header, res.StatusCode, b)
		}
	}
}
