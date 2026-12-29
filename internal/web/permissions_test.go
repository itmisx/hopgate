package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

func TestRolePermissions(t *testing.T) {
	for in, want := range map[string]string{
		"sql.delete terminal.write": "terminal.open terminal.write sql.read sql.delete", // in order, with what they need
		"audit.view":                "audit.view",
		"clusters.manage nonsense":  "clusters.manage",
		"nonsense":                  "",
		"":                          "",
	} {
		var l []permission
		for _, p := range strings.Fields(in) {
			l = append(l, permission(p))
		}
		got, err := checkPermissions(l)
		var names []string
		for _, p := range got {
			names = append(names, string(p))
		}
		if strings.Join(names, " ") != want || (err != nil) != (want == "") {
			t.Errorf("%q: %v %v", in, names, err)
		}
	}

	db := openDB(t, t.TempDir())
	// From before there were permissions, with a role that happens to have the
	// name of a new one.
	if err := db.Put(store.Users, []byte(`{"users":[],"roles":[{"name":"dev","description":""},{"name":"viewer","description":"ours"}]}`)); err != nil {
		t.Fatal(err)
	}
	us, err := openUsers(db, false, func() string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	st, err := us.read()
	if err != nil || len(st.Roles) != 3 || st.Roles[0].Name != "editor" || st.Roles[2].Description != "ours" {
		t.Fatalf("%+v %v", st.Roles, err)
	}
	for _, c := range []struct {
		u    user
		p    permission
		want bool
	}{
		{user{}, sqlDelete, true}, {user{}, servicesManage, false},
		{user{Roles: []string{"dev"}}, sqlDelete, true}, {user{Roles: []string{"dev"}}, auditView, false},
		{user{Roles: []string{"viewer"}}, sqlDelete, true},
		{user{Roles: []string{"editor"}}, sqlDelete, false}, {user{Roles: []string{"editor"}}, servicesManage, true},
		{user{Roles: []string{"gone"}}, sqlRead, false},
		// A name from single sign-on gives nothing by itself.
		{user{OIDCRoles: []string{"editor"}}, servicesManage, false},
		{user{OIDCRoles: []string{"editor"}, Roles: []string{"dev"}}, servicesManage, false},
		// Unless it is mapped.
		{user{OIDCRoles: []string{"x"}, MappedRoles: []string{"editor"}}, servicesManage, true},
		{user{MappedRoles: []string{"editor"}, Roles: []string{"dev"}}, sqlDelete, true},
	} {
		s := &session{permissions: st.permissions(&c.u)}
		if s.can(c.p) != c.want || s.can(adminOnly) {
			t.Errorf("%+v %s: %v", c.u, c.p, !c.want)
		}
	}
	for _, r := range builtinRoles {
		if got, err := checkPermissions(r.Permissions); err != nil || !slices.Equal(got, r.Permissions) {
			t.Errorf("%s: %v %v", r.Name, got, err)
		}
	}
}

// person adds a user and returns their browser.
func (e *env) person(name string, roles ...string) *env {
	e.t.Helper()
	list, _ := json.Marshal(roles)
	var out struct{ Password string }
	if err := json.Unmarshal([]byte(e.manage(200, "POST", "/api/users", `{"name":"`+name+`","roles":`+string(list)+`}`)), &out); err != nil {
		e.t.Fatal(err)
	}
	b := e.browser()
	b.ui, b.remote, b.plain = e.ui, e.remote, e.plain
	b.loginAs(name, out.Password)
	if code, body := b.post("/api/account/password/skip", `{}`); code != 204 {
		e.t.Fatal(code, body)
	}
	return b
}

func (e *env) status(want int, method, path, body string) string {
	e.t.Helper()
	res, out := e.do(method, e.con+path, strings.NewReader(body), "Origin", e.base)
	if res.StatusCode != want {
		e.t.Errorf("%s %s: %d %s, want %d", method, path, res.StatusCode, out, want)
	}
	return out
}

// opens starts a session and returns it with its first message.
func (e *env) opens(ctx context.Context, service string) (*websocket.Conn, termMsg) {
	e.t.Helper()
	c := e.term(ctx, service)
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","username":"root","password":"pw","cols":80,"rows":24}`))
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			e.t.Fatal(err)
		}
		var m termMsg
		if json.Unmarshal(b, &m); m.Type != "hostkey" {
			return c, m
		}
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"accept"}`))
	}
}

func (e *env) refused(ctx context.Context, service string) {
	e.t.Helper()
	_, res, err := websocket.Dial(ctx, e.con+"/api/terminal?cluster=office&service="+service, &websocket.DialOptions{
		HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {e.base}}, Subprotocols: []string{terminalProtocol, e.token},
	})
	if err == nil || res == nil || res.StatusCode != 403 {
		e.t.Errorf("%s: %v", service, err)
	}
}

func TestPermissions(t *testing.T) {
	t.Parallel()
	k8s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"gitVersion":"v1"}`) }))
	defer k8s.Close()
	e := newEnv(t, false)
	kubeconfig, _ := json.Marshal(fmt.Sprintf(`{"current-context":"x","contexts":[{"name":"x","context":{"cluster":"c","user":"u"}}],
		"clusters":[{"name":"c","cluster":{"server":"%s"}}],"users":[{"name":"u","user":{"token":"t"}}]}`, k8s.URL))
	for _, s := range []config.Service{
		{Name: "k", Type: config.TypeK8s},
		{Name: "lab", Type: "shell", Command: "/bin/sh", AllowedRoles: []string{"viewer", "editor"}},
		{Name: "ops-only", Type: "web", Target: e.plain.URL, AllowedRoles: []string{"ops"}},
	} {
		if s.Type == config.TypeK8s {
			_ = json.Unmarshal(kubeconfig, &s.Kubeconfig)
		}
		if err := e.remote.AddService(s); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return e.ui.Service("office", "ops-only") != nil })
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old"), []byte("old content"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := func(v map[string]any) string { b, _ := json.Marshal(v); return string(b) }
	at := func(name string) string { return in(map[string]any{"path": filepath.Join(dir, name)}) }
	upload := in(map[string]any{"upload": true, "path": dir, "name": "up"})

	viewer := e.person("vera", "viewer")
	if me := viewer.status(200, "GET", "/api/me", ""); !strings.Contains(me, `"admin":false,"permissions":["web.use","files.read","sql.read","k8s.read"]`) {
		t.Errorf("me: %s", me)
	}
	if viewer.sees("ops-only") || !viewer.sees("lab") || strings.Contains(viewer.status(200, "GET", "/api/clusters", ""), "settings") {
		t.Error("services of a viewer")
	}
	if res, body := viewer.get(viewer.con + "/open/office/app?next=/hello"); res.StatusCode != 200 {
		t.Errorf("web: %d %s", res.StatusCode, body)
	}
	// Terminals show files only, however the cluster logs in.
	for _, service := range []string{"lab", "managed", "shell"} {
		c, m := viewer.opens(ctx, service)
		if m.Type != "ready" || !m.FilesOnly {
			t.Fatalf("%s: %+v", service, m)
		}
		c.Write(ctx, websocket.MessageBinary, []byte("touch "+filepath.Join(dir, "typed")+"\r"))
		p := "/api/terminals/" + m.ID
		if out := viewer.status(200, "POST", p+"/files/list", at("")); !strings.Contains(out, `"old"`) {
			t.Errorf("list: %s", out)
		}
		var tk struct{ Ticket string }
		json.Unmarshal([]byte(viewer.status(200, "POST", p+"/transfers", at("old"))), &tk)
		if _, body := viewer.get(viewer.con + "/api/transfers/" + tk.Ticket); body != "old content" {
			t.Errorf("download: %q", body)
		}
		viewer.status(403, "POST", p+"/transfers", upload)
		viewer.status(403, "POST", p+"/files/mkdir", at("new"))
		viewer.status(403, "POST", p+"/files/delete", at("old"))
	}
	c, m := viewer.opens(ctx, "k")
	kube := "/api/kube/" + m.ID + "/api/v1/namespaces/a/"
	viewer.status(200, "GET", kube+"pods", "")
	viewer.status(403, "GET", kube+"secrets", "")
	viewer.status(403, "PATCH", kube+"pods/b", "{}")
	viewer.status(403, "DELETE", kube+"pods/b", "{}")
	viewer.refused(ctx, "k&namespace=a&pod=b")
	c.Close(closedByUser, "")
	for _, r := range [][2]string{{"POST", "/api/services"}, {"PUT", "/api/services/x"}, {"DELETE", "/api/services/x"}, {"POST", "/api/services/test"}, {"DELETE", "/api/host-keys/office/shell"},
		{"POST", "/api/join-tokens"}, {"POST", "/api/clusters"}, {"PUT", "/api/clusters/office/in"}, {"DELETE", "/api/clusters/office/in"},
		{"GET", "/api/audit"}, {"GET", "/api/audit/users"}, {"GET", "/api/users"}, {"GET", "/api/roles"}, {"GET", "/api/oidc"}, {"PUT", "/api/oidc"}} {
		viewer.status(403, r[0], r[1], `{}`)
	}

	editor := e.person("eddi", "editor")
	term, m := editor.opens(ctx, "lab")
	if m.Type != "ready" || m.FilesOnly {
		t.Fatalf("%+v", m)
	}
	var screen strings.Builder
	shows := func(want string) {
		t.Helper()
		for !strings.Contains(screen.String(), want) {
			typ, b, err := term.Read(ctx)
			if err != nil {
				t.Fatalf("%v, no %q in %q", err, want, screen.String())
			}
			if typ == websocket.MessageBinary {
				screen.Write(b)
			}
		}
	}
	keys := func(s string) { term.Write(ctx, websocket.MessageBinary, []byte(s)) }
	prompt := "$ "
	if os.Getuid() == 0 {
		prompt = "# "
	}
	shows(prompt) // typed any earlier, it would be shown before the prompt
	keys("PS1='ready> '; cd '" + dir + "'\r")
	shows("\nready> ")
	keys("touch made; echo mark-$((1+1))\r")
	shows("mark-2")
	keys("rm old\r")
	shows("[已拦截] 当前账号缺少权限：终端：执行删除类命令")
	keys("ls; echo mark-$((1+2))\r")
	shows("mark-3")
	for _, f := range []string{"made", "old"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	p := "/api/terminals/" + m.ID
	editor.status(200, "POST", p+"/transfers", upload)
	editor.status(200, "POST", p+"/files/mkdir", at("new"))
	editor.status(403, "POST", p+"/files/delete", at("old"))
	c, m = editor.opens(ctx, "k")
	kube = "/api/kube/" + m.ID + "/api/v1/namespaces/a/"
	editor.status(200, "PATCH", kube+"pods/b", "{}")
	editor.status(403, "DELETE", kube+"pods/b", "{}")
	editor.status(403, "PATCH", kube+"secrets/b", "{}")
	c.Close(closedByUser, "")

	// Managing services, except for those that lead to this machine.
	web := `{"name":"mine","type":"web","target":"` + e.plain.URL + `","allowedRoles":["viewer"]}`
	editor.status(400, "POST", "/api/services", web)
	editor.status(200, "POST", "/api/services", strings.Replace(web, `["viewer"]`, `["viewer","editor"]`, 1))
	if out := editor.status(400, "POST", "/api/services", `{"name":"sh","type":"shell"}`); !strings.Contains(out, "admin") {
		t.Errorf("shell: %s", out)
	}
	editor.status(400, "POST", "/api/services", `{"name":"pod","type":"k8s"}`)
	if err := e.ui.AddService(config.Service{Name: "host", Type: "shell"}); err != nil {
		t.Fatal(err)
	}
	editor.status(400, "DELETE", "/api/services/host", `{}`)
	editor.status(400, "PUT", "/api/services/host", `{"type":"shell","allowedRoles":["editor"]}`)
	var clusters []clusterJSON
	json.Unmarshal([]byte(editor.status(200, "GET", "/api/clusters", "")), &clusters)
	found := map[string]serviceJSON{}
	for _, c := range clusters {
		for _, s := range c.Services {
			found[s.Name] = s
		}
	}
	// What is not for the editor is listed, but no more.
	if s := found["mine"]; s.Settings == nil || !s.Usable || len(s.AllowedRoles) != 2 {
		t.Errorf("%+v", s)
	}
	if s := found["ops-only"]; s.Usable || s.Settings != nil || !found["app"].Usable || found["host"].Settings != nil {
		t.Errorf("%+v", s)
	}
	editor.status(200, "DELETE", "/api/services/mine", `{}`)
	if out := editor.status(200, "GET", "/api/roles", ""); !strings.Contains(out, `"viewer"`) || strings.Contains(out, "eddi") {
		t.Errorf("roles: %s", out)
	}
	editor.status(403, "POST", "/api/join-tokens", `{}`)
	editor.status(403, "GET", "/api/audit", "")

	// Without a terminal there is nothing to replay, which others must know.
	var mine []recordingInfo
	json.Unmarshal([]byte(viewer.status(200, "GET", "/api/recordings", "")), &mine)
	for _, r := range mine {
		var info recordingInfo
		json.Unmarshal([]byte(viewer.status(200, "GET", "/api/recordings/"+r.ID+"/info", "")), &info)
		if only := r.Type == "terminal"; r.FilesOnly != only || info.FilesOnly != only || info.ID != r.ID || only && len(info.Files) != 1 {
			t.Errorf("%+v %+v", r, info)
		}
		editor.status(404, "GET", "/api/recordings/"+r.ID+"/info", "")
	}
	if len(mine) == 0 {
		t.Error("no recordings")
	}
	for _, ev := range e.events() {
		if ev.Action == auditFile+"download" && !ev.FilesOnly {
			t.Errorf("%+v", ev)
		}
	}
	// Other permissions, and all recordings only with one of them.
	e.manage(400, "POST", "/api/roles", `{"name":"auditor"}`)
	e.manage(200, "POST", "/api/roles", `{"name":"auditor","permissions":["audit.view","recordings.view"]}`)
	auditor := e.person("ada", "auditor")
	auditor.status(200, "GET", "/api/audit", "")
	auditor.status(200, "GET", "/api/audit/users", "")
	auditor.status(403, "GET", "/api/users", "")
	auditor.refused(ctx, "lab")
	if res, _ := auditor.get(auditor.con + "/open/office/app"); res.StatusCode != 403 {
		t.Errorf("web without permission: %d", res.StatusCode)
	}
	if all, own := auditor.status(200, "GET", "/api/recordings", ""), viewer.status(200, "GET", "/api/recordings", ""); !strings.Contains(all, "eddi") || !strings.Contains(all, "vera") || strings.Contains(own, "eddi") || !strings.Contains(own, "vera") {
		t.Error("recordings")
	}

	// Changes of a role apply at once, unless they change nothing.
	e.manage(400, "DELETE", "/api/roles?name=viewer", `{}`)
	if out := e.manage(400, "DELETE", "/api/roles?name=auditor", `{}`); !strings.Contains(out, "ada") {
		t.Errorf("a role whose loss would give more: %s", out)
	}
	e.manage(200, "PUT", "/api/roles", `{"name":"viewer","description":"x","permissions":["k8s.read","web.use","files.read","sql.read"]}`)
	if viewer.loggedOut() {
		t.Error("logged out by a new description")
	}
	e.manage(200, "PUT", "/api/roles", `{"name":"viewer","description":"x","permissions":["web.use"]}`)
	if !viewer.loggedOut() || editor.loggedOut() {
		t.Error("sessions after changing a role")
	}

	var log []string
	for _, ev := range e.events() {
		log = append(log, strings.Join([]string{ev.User, ev.Action, ev.Service, ev.Detail, ev.Result, fmt.Sprint(ev.Failed)}, " "))
	}
	all := strings.Join(log, "\n")
	for _, want := range []string{
		"eddi terminal.blocked lab rm old 缺少权限：终端：执行删除类命令 true",
		"vera file.open lab ",
		"vera file.delete lab " + filepath.Join(dir, "old") + " 当前账号无“文件：删除”权限 true",
		"vera k8s.request k DELETE /api/v1/namespaces/a/pods/b 当前账号无“K8s：删除资源”权限 true",
		"admin config.role_edit  角色 viewer，说明 x，权限：访问 Web 服务  false",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("not in the log: %s\n%s", want, all)
		}
	}
}
