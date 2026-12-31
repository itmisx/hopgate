package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

func (e *env) manage(want int, method, path, body string) string {
	e.t.Helper()
	resp, out := e.do(method, e.con+path, strings.NewReader(body), "Origin", e.base)
	if resp.StatusCode != want {
		e.t.Errorf("%s %s %s: %d %s", method, path, body, resp.StatusCode, out)
	}
	return out
}

func TestManageServices(t *testing.T) {
	e := newEnv(t, false)
	e.manage(401, "POST", "/api/services", `{"name":"a","type":"shell"}`)
	e.login()

	web := `{"name":"new","type":"web","target":"` + e.plain.URL + `"}`
	e.manage(200, "POST", "/api/services", web)
	e.manage(400, "POST", "/api/services", web)
	for _, bad := range []string{
		`{"name":"Bad Name","type":"web","target":"http://a"}`,
		`{"name":"x","type":"web","target":"http://a/path"}`,
		`{"name":"x","type":"ssh","target":"host"}`,
		`{"name":"x","type":"ssh","target":"host:22","auth":"password","username":"root"}`,
		`{"name":"x","type":"ssh","target":"host:22","username":"root","password":"a"}`,
		`{"name":"x","type":"ssh","target":"host:22","auth":"password","password":"a"}`,
		`{"name":"x","type":"ssh","target":"host:22","auth":"key","username":"root","privateKey":"junk"}`,
		`{"name":"x","type":"ftp"}`,
	} {
		e.manage(400, "POST", "/api/services", bad)
	}
	if resp, body := e.get(e.con + "/open/ui/new?next=/hello"); resp.StatusCode != 200 || decode(t, body)["uri"] != "/hello" {
		t.Errorf("new service: %d %s", resp.StatusCode, body)
	}

	// Secrets stay on the server and are not reused for another target.
	e.manage(200, "POST", "/api/services", `{"name":"box","type":"ssh","target":"host:22","auth":"password","username":"root","password":"s3cret"}`)
	if _, body := e.get(e.con + "/api/clusters"); strings.Contains(body, "s3cret") || !strings.Contains(body, `"settings":{"name":"box"`) {
		t.Errorf("clusters: %s", body)
	}
	e.manage(400, "PUT", "/api/services/box", `{"type":"ssh","target":"evil:22","auth":"password","username":"root"}`)
	e.manage(400, "PUT", "/api/services/box", `{"type":"ssh","target":"host:22","auth":"key","username":"root"}`)
	e.manage(200, "PUT", "/api/services/box", `{"type":"ssh","target":"host:22","auth":"password","username":"root"}`)
	if got := e.ui.ManagedServices()["box"]; got.Password != "s3cret" || got.Target != "host:22" {
		t.Errorf("%+v", got)
	}
	// Changing the method drops the other secret.
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(priv, "")
	key, _ := json.Marshal(string(pem.EncodeToMemory(block)))
	e.manage(200, "PUT", "/api/services/box", `{"type":"ssh","target":"host:22","auth":"key","username":"root","privateKey":`+string(key)+`}`)
	if got := e.ui.ManagedServices()["box"]; got.Password != "" || got.PrivateKey == "" {
		t.Error("switch to key")
	}
	if _, body := e.get(e.con + "/api/clusters"); strings.Contains(body, "PRIVATE KEY") || !strings.Contains(body, `"auth":"key"`) {
		t.Errorf("clusters: %s", body)
	}
	e.manage(200, "PUT", "/api/services/box", `{"type":"ssh","target":"host:22","auth":"ask"}`)
	if got := e.ui.ManagedServices()["box"]; got.Username != "" || got.PrivateKey != "" {
		t.Error("switch to ask")
	}
	e.manage(200, "DELETE", "/api/services/box", `{}`)
	e.manage(404, "DELETE", "/api/services/box", `{}`)

	// The config file's connections cannot be changed here.
	e.manage(400, "DELETE", "/api/clusters/office/in", `{}`)
	var tok struct{ Token, Address string }
	json.Unmarshal([]byte(e.manage(200, "POST", "/api/join-tokens", `{}`)), &tok)
	if tok.Token == "" || !strings.HasPrefix(tok.Address, "tunnel.test:") {
		t.Errorf("%+v", tok)
	}
	e.manage(400, "POST", "/api/clusters", `{"address":"nowhere","token":"x"}`)

	// Another site must not be able to do any of this.
	if resp, _ := e.do("POST", e.con+"/api/services", io.NopCloser(strings.NewReader(`{"name":"z","type":"shell"}`)), "Origin", "http://evil.test"); resp.StatusCode != 403 {
		t.Errorf("foreign origin: %d", resp.StatusCode)
	}

	// Logged in, but not an administrator.
	s := e.handler.Load()
	s.auth.mu.Lock()
	for _, sess := range s.auth.sessions {
		sess.admin = false
	}
	s.auth.mu.Unlock()
	e.manage(403, "POST", "/api/services", `{"name":"z","type":"shell"}`)
	e.manage(403, "POST", "/api/join-tokens", `{}`)
	if _, body := e.get(e.con + "/api/clusters"); strings.Contains(body, "settings") {
		t.Errorf("clusters: %s", body)
	}
}

func TestManageOther(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	add := `{"name":"box","type":"ssh","target":"host:22","auth":"password","username":"root","password":"s3cret"}`
	e.manage(400, "POST", "/api/services?cluster=office", add)
	e.manage(400, "POST", "/api/services?cluster=nowhere", add)
	e.manage(400, "PUT", "/api/clusters/office/in", `{"allowManage":true}`)
	e.manage(400, "PUT", "/api/clusters/office/in", `{}`)

	// Another cluster that joins and allows it.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{Name: "site", DataDir: t.TempDir(), HTTP: &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: "http://site.test"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, cfg.DataDir)
	site, err := cluster.New(cfg, db, log)
	if err != nil {
		t.Fatal(err)
	}
	siteWeb, err := New(cfg, db, site, log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go site.Run(ctx)
	token, _ := e.ui.NewJoinToken()
	if _, err := site.Join(ctx, config.Connect{Address: e.tunnel, Token: token, AllowManage: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, body := e.get(e.con + "/api/clusters")
		return strings.Contains(body, `"allowManage":true`)
	})

	e.manage(200, "POST", "/api/services?cluster=site", add)
	if _, body := e.get(e.con + "/api/clusters"); strings.Contains(body, "s3cret") || !strings.Contains(body, `"settings":{"name":"box"`) {
		t.Errorf("clusters: %s", body)
	}
	e.manage(400, "POST", "/api/services?cluster=site", `{"name":"sh","type":"shell"}`)
	e.manage(400, "POST", "/api/services/test?cluster=site", `{"name":"x","type":"web","target":"http://127.0.0.1:1"}`)
	e.manage(200, "DELETE", "/api/host-keys/site/box", `{}`)
	e.manage(200, "PUT", "/api/services/box?cluster=site", `{"type":"ssh","target":"host:22","auth":"password","username":"root","allowedRoles":["ops"]}`)
	if len(e.ui.ManagedServices()) != 0 || site.ManagedServices()["box"].Password != "s3cret" {
		t.Error("wrong cluster changed")
	}
	e.manage(200, "DELETE", "/api/services/box?cluster=site", `{}`)

	// Both clusters know who did it.
	theirs, _, _ := siteWeb.audit.find(auditSearch{max: 10})
	for i, want := range []string{auditServiceRemove, auditServiceEdit, auditHostKey, auditServiceAdd} {
		for _, x := range []struct {
			ev            auditEvent
			user, account string
		}{{e.events()[i], "admin", "password"}, {theirs[i], "admin@ui", "cluster:ui"}} {
			if x.ev.Action != want || x.ev.User != x.user || x.ev.Account != x.account || x.ev.Cluster != "site" || x.ev.Service != "box" || x.ev.Type != "terminal" || x.ev.Remote != "127.0.0.1" {
				t.Errorf("%d: %+v", i, x.ev)
			}
		}
	}
	if len(theirs) != 4 {
		t.Errorf("%+v", theirs)
	}
	// Host keys go with the services, or with their cluster.
	keys := e.handler.Load().hostKeys
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	key, _ := ssh.NewPublicKey(pub)
	for _, id := range []string{"site/box host:22", "site/other host:22", "site2/x host:22"} {
		keys.Set(id, key)
	}
	e.manage(200, "POST", "/api/services?cluster=site", add)
	e.manage(200, "DELETE", "/api/services/box?cluster=site", `{}`)
	if keys.Get("site/box host:22") != "" || keys.Get("site/other host:22") == "" {
		t.Error("removed service")
	}
	e.manage(200, "DELETE", "/api/clusters/site/in", `{}`)
	if keys.Get("site/other host:22") != "" || keys.Get("site2/x host:22") == "" {
		t.Error("removed cluster")
	}
	e.become("bob", "oidc:7")
	e.manage(403, "POST", "/api/services?cluster=site", add)
	if _, body := e.get(e.con + "/api/clusters"); strings.Contains(body, "settings") {
		t.Errorf("clusters: %s", body)
	}
}

func TestOIDCAdmin(t *testing.T) {
	o := &oidcLogin{cfg: &config.OIDC{AllowAll: true}}
	id := identity{subject: "1", roles: []string{"ops"}}
	if o.isAdmin(id) {
		t.Error("nobody is an administrator unless configured")
	}
	o.cfg.RoleMapping = map[string]string{"ops": "admin", "dev": "editor", "qa": "editor"}
	if !o.isAdmin(id) || o.isAdmin(identity{subject: "2", roles: []string{"admin", "dev"}}) {
		t.Error("mapped to admin")
	}
	id.roles = []string{"qa", "ops", "viewer", "dev"}
	if got := o.mapped(id); len(got) != 1 || got[0] != "editor" {
		t.Errorf("mapped: %q", got)
	}
}

func TestTestService(t *testing.T) {
	e := newEnv(t, false)
	e.login()
	test := func(code int, path, body, want string) {
		t.Helper()
		if got := e.manage(code, "POST", "/api/services/"+path, body); !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
	addr := sshServer(t)
	plain := strings.TrimPrefix(e.plain.URL, "http://")
	login := func(target, password string) string {
		return fmt.Sprintf(`{"name":"box","type":"ssh","target":"%s","auth":"password","username":"root","password":"%s"}`, target, password)
	}
	test(200, "test", `{"name":"x","type":"web","target":"`+e.plain.URL+`"}`, "HTTP 200")
	test(400, "test", `{"name":"x","type":"web","target":"`+e.secure.URL+`"}`, "自签")
	test(200, "test", `{"name":"x","type":"web","target":"`+e.secure.URL+`","insecureSkipVerify":true}`, "HTTP 200")
	test(400, "test", `{"name":"x","type":"web","target":"https://`+plain+`"}`, "http://")
	test(400, "test", `{"name":"x","type":"web","target":"http://127.0.0.1:1"}`, "连接被拒绝")
	test(400, "test", `{"name":"x","type":"web","target":"http://`+addr+`"}`, "未收到有效的 HTTP 响应")
	test(200, "test", `{"name":"x","type":"ssh","target":"`+addr+`","auth":"ask"}`, "连接成功")
	test(400, "test", login(addr, "wrong"), "认证失败")
	test(200, "test", login(addr, "pw"), "SHA256:")
	test(400, "test", `{"name":"x","type":"mysql","target":"127.0.0.1:1","username":"root"}`, "连接被拒绝")
	test(400, "test", `{"name":"x","type":"shell"}`, "无需测试")

	k8s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, `{"gitVersion":"v1.99.0"}`)
	}))
	defer k8s.Close()
	config := func(server, token string) string {
		b, _ := json.Marshal(fmt.Sprintf(`{"current-context":"x","contexts":[{"name":"x","context":{"cluster":"c","user":"u"}}],
			"clusters":[{"name":"c","cluster":{"server":"%s"}}],"users":[{"name":"u","user":{"token":"%s"}}]}`, server, token))
		return `{"name":"x","type":"k8s","kubeconfig":` + string(b) + `}`
	}
	test(200, "test", config(k8s.URL, "good"), "v1.99.0")
	test(400, "test", config(k8s.URL, "bad"), "凭证无效")
	test(400, "test", config("http://127.0.0.1:1", "good"), "无法连接")

	// Nothing of this is kept.
	if n := len(e.ui.ManagedServices()); n != 0 {
		t.Errorf("%d services", n)
	}
	if b, err := e.db.Get(store.ManagedHostKeys); err != nil || b != nil {
		t.Error("host key kept")
	}

	// An edited service uses its saved password, but for the same target only.
	test(404, "box/test", login(addr, "pw"), "")
	e.manage(200, "POST", "/api/services", login(addr, "pw"))
	if e.ui.HasHostKey("box") {
		t.Error("host key kept")
	}
	test(200, "box/test", login(addr, ""), "登录成功")
	test(400, "box/test", login("127.0.0.1:1", ""), "请填写密码")

	s := e.handler.Load()
	s.auth.mu.Lock()
	for _, sess := range s.auth.sessions {
		sess.admin = false
	}
	s.auth.mu.Unlock()
	test(403, "test", `{"name":"x","type":"web","target":"`+e.plain.URL+`"}`, "")
}

// A test has to send the same Host as the proxy, or it says nothing about it.
func TestTestServiceHost(t *testing.T) {
	for _, subdomains := range []bool{false, true} {
		e := newEnv(t, subdomains)
		e.login()
		hosts := make(chan string, 1)
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hosts <- r.Host
			if r.Host != "wiki.internal" {
				w.WriteHeader(403)
			}
		}))
		defer site.Close()
		web := func(host string) string {
			return `{"name":"wiki","type":"web","target":"` + site.URL + `","hostHeader":"` + host + `"}`
		}
		check := func(path, host, wantHost, want string, hint bool) {
			t.Helper()
			got := e.manage(200, "POST", "/api/services/"+path, web(host))
			if h := <-hosts; h != wantHost || !strings.Contains(got, want) || strings.Contains(got, "Host 请求头") != hint {
				t.Errorf("subdomains %v, %s with %q: sent %s, want %s; %s", subdomains, path, host, h, wantHost, got)
			}
		}
		public := strings.TrimPrefix(e.base, "http://")
		if subdomains {
			public = "wiki--ui." + public
		}
		check("test", "", public, "HTTP 403", true)
		check("test", "wiki.internal", "wiki.internal", "HTTP 200", false)

		// Testing doesn't save it, and the proxy does the same.
		e.manage(200, "POST", "/api/services", web(""))
		check("wiki/test", "", public, "HTTP 403", true)
		if resp, _ := e.get(e.con + "/open/ui/wiki"); resp.StatusCode != 403 {
			t.Errorf("opened: %d", resp.StatusCode)
		}
		if h := <-hosts; h != public {
			t.Errorf("subdomains %v: the proxy sent %s, want %s", subdomains, h, public)
		}
	}
}

func TestTestServiceTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	lis := listen(t) // accepts and says nothing
	t.Cleanup(func() { lis.Close() })
	for _, body := range []string{`"type":"ssh","auth":"ask"`, `"type":"ssh","auth":"password","username":"a","password":"b"`, `"type":"mysql","username":"a"`, `"type":"postgres","username":"a"`} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			if got := e.manage(400, "POST", "/api/services/test", `{"name":"x","target":"`+lis.Addr().String()+`",`+body+`}`); !strings.Contains(got, "超时") {
				t.Error(got)
			}
		})
	}
}
