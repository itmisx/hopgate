package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/database"
)

// become turns the current login into one of somebody else.
func (e *env) become(user, account string, roles ...string) {
	a := e.handler.Load().auth
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, s := range a.sessions {
		// Requests that are still running go on with the former one.
		now := &session{user: user, account: account, roles: roles, method: s.method, token: s.token, permissions: s.permissions, askChange: s.askChange, credential: s.credential, expires: s.expires, end: s.end}
		a.start(key, now)
		for id, g := range a.grants {
			if g.sess == s {
				g.sess = now
				a.grants[id] = g
			}
		}
	}
}

func (e *env) events() []auditEvent {
	e.t.Helper()
	list, _, err := e.handler.Load().audit.find(auditSearch{max: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return list
}

func TestAllowedRoles(t *testing.T) {
	for _, subs := range []bool{false, true} {
		t.Run(fmt.Sprint("subdomains ", subs), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, subs)
			// On another cluster, so this also tests that its rules get here.
			for _, s := range []config.Service{
				{Name: "secret", Type: "web", Target: e.plain.URL, AllowedRoles: []string{"dev", "ops"}},
				{Name: "secret-shell", Type: "shell", Command: "/bin/sh", AllowedRoles: []string{"ops"}},
			} {
				if err := e.remote.AddService(s); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, func() bool { return e.ui.Service("office", "secret-shell") != nil })
			e.login()
			open := func() int {
				resp, _ := e.get(e.con + "/open/office/secret?next=/hello")
				return resp.StatusCode
			}
			term := func(service string) error {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				c, _, err := websocket.Dial(ctx, e.con+"/api/terminal?cluster=office&service="+service, &websocket.DialOptions{
					HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {e.base}}, Subprotocols: []string{terminalProtocol, e.token},
				})
				if err == nil {
					c.Close(closedByUser, "")
				}
				return err
			}
			list := func() string { _, body := e.get(e.con + "/api/clusters"); return body }

			if open() != 200 || term("secret-shell") != nil || !strings.Contains(list(), `"allowedRoles":["dev","ops"]`) {
				t.Error("administrators may use everything")
			}
			e.become("bob", "oidc:7", "dev")
			if open() != 200 || term("secret-shell") == nil || term("managed") != nil {
				t.Error("one role of two")
			}
			if l := list(); !strings.Contains(l, `"secret"`) || strings.Contains(l, "secret-shell") || strings.Contains(l, "allowedRoles") {
				t.Errorf("list %s", l)
			}
			e.become("bob", "oidc:7", "other")
			if open() != 403 || strings.Contains(list(), "secret") {
				t.Error("allowed without the role")
			}
			// The page that is already open.
			page := e.base + "/hello"
			if subs {
				page = strings.Replace(e.base, "://", "://secret--office.", 1) + "/hello"
			}
			if resp, _ := e.get(page); resp.StatusCode != 403 {
				t.Errorf("request to selected service: %d", resp.StatusCode)
			}
			denied := 0
			for _, ev := range e.events() {
				if ev.Action == auditDenied && ev.User == "bob" {
					denied++
				}
			}
			if denied != 2 { // the shell and the web service, each once
				t.Errorf("%d denied: %+v", denied, e.events())
			}
			e.become("bob", "oidc:7")
			if open() != 403 {
				t.Error("allowed without any role")
			}
		})
	}
}

func TestOwnRecordings(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	r := e.handler.Load().recordings
	ids := map[string]string{}
	for account, user := range map[string]string{"password": "admin", "oidc:7": "bob", "oidc:8": "bob", "": "bob"} {
		rec, err := r.start(recordingInfo{User: user, Account: account}, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		rec.close()
		ids[account] = rec.info.ID
	}
	count := func() int {
		var l []recordingInfo
		_, body := e.get(e.con + "/api/recordings")
		json.Unmarshal([]byte(body), &l)
		return len(l)
	}
	if n := count(); n != 4 {
		t.Errorf("administrator sees %d", n)
	}
	e.become("bob", "oidc:7")
	if n := count(); n != 1 {
		t.Errorf("user sees %d", n)
	}
	for account, id := range ids {
		want := map[bool]int{true: 200, false: 404}[account == "oidc:7"]
		if resp, _ := e.get(e.con + "/api/recordings/" + id); resp.StatusCode != want {
			t.Errorf("recording of %q: %d", account, resp.StatusCode)
		}
	}
}

func TestAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.post("/api/login", `{"username":"hunter2","password":"wrong"}`)
	e.login()
	for range 3 {
		e.get(e.con + "/open/office/app?next=/hello")
	}
	e.manage(200, "POST", "/api/services", `{"name":"box","type":"ssh","target":"host:22","auth":"password","username":"root","password":"s3cret","allowedRoles":[" ops ","ops",""]}`)
	e.manage(400, "POST", "/api/services", `{"name":"box","type":"web","target":"http://host"}`)
	e.manage(200, "PUT", "/api/services/box", `{"type":"ssh","target":"host:22","auth":"password","username":"root"}`)
	e.manage(200, "DELETE", "/api/services/box", `{}`)
	e.manage(200, "POST", "/api/join-tokens", `{}`)

	var got []string
	for _, ev := range e.events() {
		got = append(got, ev.Action)
		if ev.Remote != "127.0.0.1" || time.Since(ev.Time) > time.Minute || (ev.User == "admin") == (ev.Action == auditLoginFailed) {
			t.Errorf("%+v", ev)
		}
		if ev.Action == auditServiceAdd && (ev.Service != "box" || ev.Detail != "ssh host:22，账号 root，允许的角色：ops") {
			t.Errorf("%+v", ev)
		}
	}
	want := []string{auditJoinToken, auditServiceRemove, auditServiceEdit, auditServiceAdd, auditWeb, auditLogin, auditLoginFailed}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v", got)
	}
	files, _ := filepath.Glob(filepath.Join(e.dataDir, "audit", "*"))
	b, _ := os.ReadFile(files[0])
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "s3cret") {
		t.Errorf("secrets in %s", b)
	}

	var page struct {
		Events []auditEvent
		Next   string
		Total  *int
	}
	fetch := func(q string) int {
		page.Events, page.Next, page.Total = nil, "", nil
		resp, body := e.get(e.con + "/api/audit" + q)
		json.Unmarshal([]byte(body), &page)
		return resp.StatusCode
	}
	if fetch("?kind=config&q=BOX"); len(page.Events) != 3 {
		t.Errorf("search found %+v", page.Events)
	}
	for q, want := range map[string]int{
		"?kind=config": 4, "?kind=use": 1, "?kind=login": 2, "?kind=use&type=web": 1, "?type=terminal": 3, "?type=mysql": 0,
		"?user=admin": 6, "?user=adm": 0, "?user=admin&type=terminal&q=ops": 1,
		"?from=" + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339): 7,
		"?from=" + time.Now().Add(time.Minute).UTC().Format(time.RFC3339):  0,
		"?to=" + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339):   0,
		"?to=" + time.Now().Add(time.Minute).UTC().Format(time.RFC3339):    7,
	} {
		if code := fetch(q); code != 200 || len(page.Events) != want || page.Total == nil || *page.Total != want {
			t.Errorf("%s: %d, found %d, want %d, total %v", q, code, len(page.Events), want, page.Total)
		}
	}
	if fetch("?kind=config&limit=3"); len(page.Events) != 3 || page.Next == "" || page.Total == nil || *page.Total != 4 {
		t.Errorf("first page: %+v", page)
	}
	if fetch("?kind=config&limit=3&before=" + page.Next); len(page.Events) != 1 || page.Next != "" || page.Total != nil {
		t.Errorf("second page: %+v", page)
	}
	for _, q := range []string{"?limit=0", "?limit=-1", "?limit=201", "?limit=x"} {
		if code := fetch(q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if resp, body := e.get(e.con + "/api/audit/users"); resp.StatusCode != 200 || strings.TrimSpace(body) != `["admin"]` {
		t.Errorf("users %s", body)
	}
	if fetch("?from=yesterday") != 400 || fetch("?before=junk") != 400 || fetch("?before=2026-01-01_x") != 400 || fetch("?before=../x_1") != 400 {
		t.Error("bad position accepted")
	}
	e.become("bob", "oidc:7")
	if code := fetch(""); code != 403 {
		t.Errorf("user reads audit log: %d", code)
	}
	if resp, _ := e.get(e.con + "/api/audit/users"); resp.StatusCode != 403 {
		t.Errorf("user reads names: %d", resp.StatusCode)
	}
	e.post("/api/logout", "")
	if ev := e.events()[0]; ev.Action != auditLogout || ev.User != "bob" || ev.Account != "oidc:7" {
		t.Errorf("%+v", ev)
	}
	if code := fetch(""); code != 401 {
		t.Errorf("logged out: %d", code)
	}
}

func TestAuditPages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := openAudit(dir, "", 30, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	day := func(ago int) string { return time.Now().AddDate(0, 0, -ago).Format(auditDay) }
	write := func(day string, from, n int) {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "{\"action\":\"x\",\"detail\":\"%d\"}\n", from+i)
		}
		os.WriteFile(filepath.Join(dir, "audit", day+".jsonl"), []byte(b.String()+`{"cut off`), 0o600)
	}
	write(day(40), 0, 5)
	write(day(3), 0, 250)
	write(day(2), 250, 150)
	os.WriteFile(filepath.Join(dir, "audit", "notes.txt"), nil, 0o600)
	a.add(auditEvent{Action: "x", Detail: "400"})
	a.cleanUp()
	if _, err := os.Stat(filepath.Join(dir, "audit", day(40)+".jsonl")); err == nil {
		t.Error("old events kept")
	}
	want := 400
	var before int64
	for pages := 0; ; pages++ {
		list, next, err := a.find(auditSearch{before: before, max: 100})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if e.Detail != fmt.Sprint(want) {
				t.Fatalf("got %s, want %d", e.Detail, want)
			}
			want--
		}
		if next == 0 {
			if want != -1 || pages != 4 {
				t.Errorf("ended before %d on page %d", want, pages)
			}
			break
		}
		before = next
	}
	for limit, want := range map[int]int{1000: 401, 401: 401, 400: 400} {
		if n, err := a.index.count(auditSearch{}, limit); n != want || err != nil {
			t.Errorf("counted %d %v up to %d", n, err, limit)
		}
	}
}

func TestAuditRange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := openAudit(dir, "", 0, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour int) time.Time { return time.Date(2026, 3, day, hour, 0, 0, 0, time.Local) }
	add := func(day int, tail string, users ...string) {
		f, err := os.OpenFile(filepath.Join(dir, "audit", at(day, 0).Format(auditDay)+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for i, u := range users {
			b, _ := json.Marshal(auditEvent{Time: at(day, i), User: u, Detail: fmt.Sprintf("%d/%d", day, i)})
			f.Write(append(b, '\n'))
		}
		f.WriteString(tail)
	}
	users := func(want string) {
		t.Helper()
		if names, err := a.index.userNames(); err != nil || fmt.Sprint(names) != want {
			t.Errorf("users %v %v, want %s", names, err, want)
		}
	}
	users("[]")
	add(1, "", "eve", "", "eve")
	add(2, "", "bob", "amy", "bob")
	add(3, `{"user":"zo`, "bob")
	users("[amy bob eve]")
	add(3, "e\"}\n") // the rest of the line
	users("[amy bob eve zoe]")
	for _, c := range []struct {
		from, to time.Time
		want     string
	}{
		{time.Time{}, at(1, 2), "1/1 1/0"},
		{at(1, 2), at(2, 1), "2/0 1/2"},
		{at(2, 1).UTC(), at(3, 0).UTC(), "2/2 2/1"},
		{at(2, 2), at(4, 0), "3/0 2/2"},
		{at(2, 2), at(2, 1), ""},
	} {
		list, next, err := a.find(auditSearch{from: c.from, to: c.to, max: 10})
		var got []string
		for _, e := range list {
			got = append(got, e.Detail)
		}
		if strings.Join(got, " ") != c.want || next != 0 || err != nil {
			t.Errorf("%v to %v: %v %d %v, want %s", c.from, c.to, got, next, err, c.want)
		}
	}
	os.Remove(filepath.Join(dir, "audit", at(1, 0).Format(auditDay)+".jsonl"))
	users("[amy bob zoe]")
}

func TestAuditIndex(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "a b?c#%41")
	a, err := openAudit(dir, "", 0, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "audit", "index.db")
	find := func(q auditSearch, want string) {
		t.Helper()
		q.max = 10
		list, _, err := a.find(q)
		var got []string
		for _, e := range list {
			got = append(got, e.Detail)
		}
		if fmt.Sprint(got) != want || err != nil {
			t.Errorf("%+v: %v %v, want %s", q, got, err, want)
		}
	}
	a.add(auditEvent{User: "Amy", Action: auditSQL, Type: "mysql", Detail: "SELECT Ä_1"})
	a.add(auditEvent{User: "bob", Action: auditServiceAdd, Type: "web", Detail: "中文 100%"})
	find(auditSearch{}, "[中文 100% SELECT Ä_1]")
	find(auditSearch{text: "select ä_"}, "[SELECT Ä_1]") // no wildcards
	find(auditSearch{text: "%"}, "[中文 100%]")
	find(auditSearch{text: "文"}, "[中文 100%]")
	find(auditSearch{kind: "use", user: "Amy", typ: "mysql"}, "[SELECT Ä_1]")
	find(auditSearch{user: "amy"}, "[]")
	find(auditSearch{user: "' OR 1=1 --"}, "[]")
	if fi, err := os.Stat(index); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", fi, err)
	}

	stop := func(first string) {
		t.Helper()
		if err := a.index.use(func(db *sql.DB) error {
			_, err := db.Exec(first)
			return errors.Join(err, db.Close())
		}); err != nil {
			t.Fatal(err)
		}
	}
	again := func() {
		t.Helper()
		if a, err = openAudit(dir, "", 0, slog.Default()); err != nil {
			t.Fatal(err)
		}
		find(auditSearch{}, "[中文 100% SELECT Ä_1]")
	}
	stop("")
	again()
	stop("")
	if err := os.WriteFile(index, []byte(strings.Repeat("junk", 5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	again()
	stop("PRAGMA user_version = 99; DROP TABLE events") // of another version
	again()
	stop("")
	os.Remove(index)
	again()

	// Two at once, which should not be, get along.
	other, err := openAudit(dir, "", 0, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 20 {
		other.add(auditEvent{User: "x", Detail: "x"})
		for _, l := range []*auditLog{a, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if list, _, err := l.find(auditSearch{user: "x", max: 100}); err != nil || len(list) < i+1 {
					t.Errorf("%d: found %d, %v", i, len(list), err)
				}
			}()
		}
	}
	wg.Wait()

	// A file that was replaced, and one that is gone.
	day := a.file(time.Now().Format(auditDay))
	if err := os.WriteFile(day, []byte("{\"detail\":\"new\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	find(auditSearch{}, "[new]")
	os.Remove(day)
	find(auditSearch{}, "[]")
}

func TestFindClient(t *testing.T) {
	s := &Server{proxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("::1/128")}}
	for _, c := range []struct {
		from string
		via  []string
		want string
	}{
		{"1.2.3.4:5", []string{"9.9.9.9"}, "1.2.3.4"}, // not a proxy of ours
		{"10.0.0.1:5", nil, "10.0.0.1"},
		{"10.0.0.1:5", []string{"9.9.9.9"}, "9.9.9.9"},
		{"[::1]:5", []string{"2001:db8::1"}, "2001:db8::1"},
		{"[::ffff:10.0.0.1]:5", []string{"9.9.9.9"}, "9.9.9.9"},
		{"10.0.0.1:5", []string{"8.8.8.8, 9.9.9.9"}, "9.9.9.9"}, // the first was sent by the client
		{"10.0.0.1:5", []string{"8.8.8.8, 9.9.9.9, 10.1.1.1"}, "9.9.9.9"},
		{"10.0.0.1:5", []string{"8.8.8.8", "9.9.9.9, 10.1.1.1"}, "9.9.9.9"},
		{"10.0.0.1:5", []string{"9.9.9.9:1234"}, "9.9.9.9"},
		{"10.0.0.1:5", []string{"9.9.9.9, junk"}, "10.0.0.1"},
		{"10.0.0.1:5", []string{"9.9.9.9, junk, 10.1.1.1"}, "10.1.1.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr, r.Header["X-Forwarded-For"] = c.from, c.via
		if got := clientIP(s.findClient(r)); got != c.want {
			t.Errorf("%s via %q: %s, want %s", c.from, c.via, got, c.want)
		}
	}
	h := &config.HTTP{Listener: config.Listener{Address: "x"}, PublicURL: "http://x", TrustedProxies: []string{"10.0.0.5", "fd00::/8"}}
	cfg := &config.Config{Name: "a", HTTP: h}
	if err := cfg.Validate(); err != nil || len(h.Proxies()) != 2 || !h.Proxies()[0].Contains(netip.MustParseAddr("10.0.0.5")) || h.Proxies()[0].Contains(netip.MustParseAddr("10.0.0.6")) {
		t.Errorf("%v %v", h.Proxies(), err)
	}
	h.TrustedProxies = []string{"nginx"}
	if cfg.Validate() == nil {
		t.Error("name accepted")
	}
}

func TestAuditSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, id := e.open(ctx, "local")
	dir := t.TempDir()
	if code, body := e.post("/api/terminals/"+id+"/files/mkdir", fmt.Sprintf(`{"path":%q}`, dir+"/new")); code != 200 {
		t.Fatal(code, body)
	}
	e.post("/api/terminals/"+id+"/files/delete", fmt.Sprintf(`{"path":%q}`, dir+"/missing"))
	p.ws.Close(closedByUser, "")
	c := e.term(ctx, "bad-login")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":80,"rows":24}`))
	c.Read(ctx)
	c = e.term(ctx, "shell")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","username":"mallory","password":"s3cret","cols":80,"rows":24}`))
	c.Read(ctx)
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"reject"}`))
	c.Read(ctx)
	waitFor(t, func() bool { return len(e.events()) >= 6 })

	ev := e.events()
	for i, want := range []struct {
		action, service, detail string
		failed, recorded        bool
	}{
		{auditTerminal, "shell", "mallory@127.0.0.1:", true, false},
		{auditTerminal, "bad-login", "root@127.0.0.1:", true, false},
		{auditFile + "delete", "local", dir + "/missing", true, true},
		{auditFile + "mkdir", "local", dir + "/new", false, true},
		{auditTerminal, "local", "@", false, true},
	} {
		g := ev[i]
		if g.Action != want.action || g.Service != want.service || !strings.Contains(g.Detail, want.detail) || g.Failed != want.failed || (g.Recording != "") != want.recorded || g.Cluster != "office" || g.User != "admin" {
			t.Errorf("%d: %+v, want %+v", i, g, want)
		}
	}
	if b, _ := json.Marshal(ev); strings.Contains(string(b), "s3cret") {
		t.Error("password in the log")
	}
}

// An answer to one request must not hide what another one did.
func TestAuditSQLNumbers(t *testing.T) {
	s := sqlScripts{t: &webTerm{audit: func(auditEvent) {}}, open: map[int]bool{}, running: map[int]database.Request{}}
	if !s.begin(1) || s.begin(1) || !s.begin(2) {
		t.Error("unanswered")
	}
	s.answer(database.Response{ID: 1, Type: "result", Result: &database.Result{}})
	if s.begin(1) {
		t.Error("still running")
	}
	s.answer(database.Response{ID: 1, Type: "done"})
	if !s.begin(1) {
		t.Error("answered")
	}
}

func TestAuditSQL(t *testing.T) {
	var got []auditEvent
	s := sqlScripts{t: &webTerm{audit: func(e auditEvent) { got = append(got, e) }}, open: map[int]bool{}, running: map[int]database.Request{}}
	s.start(database.Request{ID: 1})
	s.answer(database.Response{ID: 1, Type: "done"})
	s.start(database.Request{ID: 2, SQL: "a; b; c"})
	s.answer(database.Response{ID: 9, Type: "reply", Result: &database.Result{SQL: "tables"}})
	s.answer(database.Response{ID: 2, Type: "result", Result: &database.Result{SQL: "a", Affected: 3, Millis: 5}})
	s.answer(database.Response{ID: 2, Type: "result", Result: &database.Result{SQL: "b", Error: "no b"}})
	s.answer(database.Response{ID: 2, Type: "done"})
	s.start(database.Request{ID: 3, SQL: "p", Offset: 100})
	s.answer(database.Response{ID: 3, Type: "result", Result: &database.Result{SQL: "p", Affected: 1}})
	s.answer(database.Response{ID: 3, Type: "done"})
	s.start(database.Request{ID: 4, SQL: "x"})
	s.answer(database.Response{ID: 4, Type: "reply", Error: "busy"})
	s.start(database.Request{ID: 5, SQL: "drop"})
	s.end()
	var out []string
	for _, e := range got {
		out = append(out, fmt.Sprintf("%s|%s|%v", e.Detail, e.Result, e.Failed))
	}
	want := "a|3 行，5 毫秒|false b|no b|true p|翻页，从第 101 行起，1 行，0 毫秒|false x|busy|true drop|会话在执行完成前结束，结果未知|true"
	if strings.Join(out, " ") != want {
		t.Errorf("got %s", strings.Join(out, " "))
	}
}

func TestAuditWeb(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	e.get(e.con + "/open/office/app?next=/page%3Ftoken=s3cret")
	e.do("GET", e.base+"/api/poll", nil, "Sec-Fetch-Mode", "cors")
	e.do("GET", e.base+"/logo.png", nil, "Sec-Fetch-Mode", "no-cors")
	for range 3 {
		e.do("POST", e.base+"/save?x=1", strings.NewReader("s3cret"))
	}
	e.do("DELETE", e.base+"/item/a%2Fb", nil)
	e.get(e.con + "/open/office/down?next=/x")
	var out []string
	for _, ev := range e.events() {
		if ev.Action == auditWeb {
			out = append(out, fmt.Sprintf("%s %s %s %v", ev.Service, ev.Detail, ev.Result, ev.Failed))
		}
	}
	if got, want := strings.Join(out, "|"), "down GET /x 无响应 true|app DELETE /item/a%2Fb 200 false|app POST /save 200 false|app GET /page 200 false"; got != want {
		t.Errorf("got %s", got)
	}
}

func TestAuditRepeats(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	s := e.handler.Load()
	var sess *session
	for _, x := range s.auth.sessions {
		sess = x
	}
	r := httptest.NewRequest("GET", "/", nil)
	before := len(e.events())
	for i := range maxNoted + 10 { // must not grow without limit
		s.noteDenied(r, sess, "c", fmt.Sprint(i%(maxNoted+5)))
	}
	if n := len(sess.noted); n > maxNoted {
		t.Errorf("%d remembered", n)
	}
	for k := range sess.noted {
		sess.noted[k] = time.Now().Add(-auditRepeat)
	}
	list, _, _ := s.audit.find(auditSearch{max: 1 << 20})
	s.noteDenied(r, sess, "c", "0")
	s.noteDenied(r, sess, "c", "0")
	again, _, _ := s.audit.find(auditSearch{max: 1 << 20})
	if len(again) != len(list)+1 || before == 0 {
		t.Errorf("%d then %d", len(list), len(again))
	}
	s.audit.add(auditEvent{Action: "x", Detail: strings.Repeat("字", maxAuditText)})
	if d := e.events()[0].Detail; len(d) > maxAuditText+100 || !strings.Contains(d, "过长") {
		t.Errorf("%d bytes", len(d))
	}
}
