package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/config"
)

func TestKubePath(t *testing.T) {
	for p, want := range map[string]bool{
		"api": true, "api/v1": true, "apis/apps/v1": true, "api/v1/pods": true, "api/v1/namespaces/a": true,
		"api/v1/namespaces/a/pods/b/log": true, "api/v1/namespaces/proxy/pods/exec": true, "apis/apps/v1/namespaces/a/deployments/b/scale": true,
		"apis/rbac.authorization.k8s.io/v1/clusterroles/system:node": true,

		"": false, "version": false, "logs/x": false, "api/v1//pods": false, "api/v1/../../metrics": false, "api/v1/proxy/x": false,
		"api/v1/namespaces/a/pods/b/exec": false, "api/v1/namespaces/a/pods/b/attach": false, "api/v1/namespaces/a/pods/b/portforward": false,
		"api/v1/namespaces/a/services/b/proxy": false, "api/v1/namespaces/a/services/b/proxy/x": false, "api/v1/nodes/n/proxy/exec": false,
	} {
		if _, ok := checkKubePath(strings.Split(p, "/")); ok != want {
			t.Errorf("%q: %v", p, ok)
		}
	}
}

func TestKube(t *testing.T) {
	type seen struct {
		url    string
		header http.Header
	}
	requests := make(chan seen, 10)
	k8s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/base/version":
			fmt.Fprint(w, `{"gitVersion":"v1.99.0"}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			requests <- seen{r.URL.String(), r.Header}
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"v4.channel.k8s.io"}})
			if err != nil {
				return
			}
			for {
				_, b, err := c.Read(r.Context())
				if err != nil {
					return
				}
				if b[0] == 0 { // echo stdin, then exit
					c.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, b[1:]...))
					c.Write(r.Context(), websocket.MessageBinary, append([]byte{3}, `{"status":"Failure","details":{"causes":[{"reason":"ExitCode","message":"7"}]}}`...))
				}
			}
		default:
			requests <- seen{r.URL.String(), r.Header}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Set-Cookie", "a=b")
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "<script>%s", b)
		}
	}))
	defer k8s.Close()

	e := newEnv(t, true)
	kubeconfig := fmt.Sprintf(`{"current-context":"x","contexts":[{"name":"x","context":{"cluster":"c","user":"u"}}],
		"clusters":[{"name":"c","cluster":{"server":"%s/base"}}],"users":[{"name":"u","user":{"token":"sa-token"}}]}`, k8s.URL)
	if err := e.remote.AddService(config.Service{Name: "k", Type: config.TypeK8s, Kubeconfig: kubeconfig}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.ui.Service("office", "k") != nil })
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	expect := func(c *websocket.Conn, typ string) termMsg {
		t.Helper()
		for {
			kind, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m termMsg
			if kind == websocket.MessageText {
				if json.Unmarshal(b, &m); m.Type != typ {
					t.Fatalf("got %s, want %s", b, typ)
				}
				return m
			}
			if string(b) != "hi" {
				t.Errorf("output %q", b)
			}
		}
	}
	c := e.term(ctx, "k")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start"}`))
	m := expect(c, "ready")
	if m.Message != "v1.99.0" {
		t.Errorf("version %q", m.Message)
	}
	u := e.con + "/api/kube/" + m.ID + "/"

	res, body := e.do("DELETE", u+"api/v1/namespaces/a/pods/b?x=1", strings.NewReader("{}"), "Origin", e.base, "Impersonate-User", "root", "Authorization", "Bearer mine")
	var got seen
	select {
	case got = <-requests:
	default:
		t.Fatalf("no request: %d %s", res.StatusCode, body)
	}
	if got.url != "/base/api/v1/namespaces/a/pods/b?x=1" || got.header.Get("Impersonate-User") != "" || got.header.Get("Cookie") != "" || got.header.Get(tokenHeader) != "" {
		t.Errorf("request %+v", got)
	}
	if res.StatusCode != 200 || body != "<script>{}" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") || res.Header.Get("Set-Cookie") != "" {
		t.Errorf("response %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, _ := e.do("DELETE", u+"api/v1/namespaces/a/pods/b", nil, "Origin", "http://evil.test"); res.StatusCode != 403 {
		t.Errorf("foreign origin: %d", res.StatusCode)
	}
	if res, _ := e.do("GET", u+"api/v1/namespaces/a/pods/b/exec", nil); res.StatusCode != 403 {
		t.Errorf("exec: %d", res.StatusCode)
	}

	// Reading secrets is noted. Only their overview, once, is not worth more.
	const table = "application/json;as=Table;v=v1;g=meta.k8s.io"
	for i, q := range []struct{ path, accept, sent string }{
		{"api/v1/secrets?limit=5", table + ",application/json", table},
		{"api/v1/secrets?limit=5", table + ",application/json", table},
		{"api/v1/secrets?limit=6", "application/json, x/y;as=Table", table},
		{"api/v1/secrets?includeObject=Object&n=3", table, table},
		{"api/v1/namespaces/a/secrets/n4", "application/json", "application/json"},
	} {
		e.do("GET", u+q.path, nil, "Accept", q.accept)
		if got := <-requests; got.header.Get("Accept") != q.sent {
			t.Errorf("%d: accept %q", i, got.header.Get("Accept"))
		}
	}

	p := e.term(ctx, "k&namespace=a&pod=b&container=main")
	p.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":80,"rows":24}`))
	expect(p, "ready")
	p.Write(ctx, websocket.MessageBinary, []byte("hi"))
	if m := expect(p, "exit"); !strings.Contains(m.Message, "7") {
		t.Errorf("exit %q", m.Message)
	}
	if got := <-requests; !strings.HasPrefix(got.url, "/base/api/v1/namespaces/a/pods/b/exec?") || !strings.Contains(got.url, "container=main") {
		t.Errorf("exec %q", got.url)
	}

	// The id is worth nothing without its tab.
	c.Close(closedByUser, "")
	waitFor(t, func() bool { res, _ := e.get(u + "api/v1/pods"); return res.StatusCode == 404 })
	list, err := e.handler.Load().recordings.list()
	if err != nil || len(list) != 2 {
		t.Fatalf("recordings %v %v", list, err)
	}
	var casts string
	for _, r := range list {
		_, body := e.get(e.con + "/api/recordings/" + r.ID)
		casts += body
	}
	if !strings.Contains(casts, "DELETE /api/v1/namespaces/a/pods/b") {
		t.Errorf("not recorded: %s", casts)
	}
	if n := strings.Count(casts, "GET /api/v1/secrets"); n != 2 { // one overview, one with everything
		t.Errorf("%d lists of secrets recorded: %s", n, casts)
	}
	if !strings.Contains(casts, "GET /api/v1/namespaces/a/secrets/n4") {
		t.Errorf("secret not recorded: %s", casts)
	}
	var logged []string
	for _, ev := range e.events() {
		if strings.HasPrefix(ev.Action, "login") {
			continue
		}
		if logged = append(logged, ev.Action+" "+ev.Service+" "+ev.Detail+" "+ev.Result); ev.Recording == "" {
			t.Errorf("%+v", ev)
		}
	}
	host := strings.TrimPrefix(k8s.URL, "http://")
	if want := []string{
		auditTerminal + " k/b " + host + " ", auditK8s + " k GET /api/v1/namespaces/a/secrets/n4 200", auditK8s + " k GET /api/v1/secrets 200",
		auditK8s + " k GET /api/v1/secrets 200", auditK8s + " k DELETE /api/v1/namespaces/a/pods/b 200", auditK8sOpen + " k " + host + " ",
	}; strings.Join(logged, "|") != strings.Join(want, "|") {
		t.Errorf("audit log %q", logged)
	}
}
