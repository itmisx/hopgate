package web

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExport(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.manage(401, "POST", "/api/export", `{"password":"secret-password"}`)
	e.login()
	e.manage(200, "POST", "/api/services", `{"name":"nas","type":"ssh","target":"10.0.0.9:22","auth":"password","username":"root","password":"nas-password"}`)
	for _, in := range []string{`{}`, `{"password":"wrong"}`} {
		if out := e.manage(400, "POST", "/api/export", in); strings.Contains(out, "nas-password") {
			t.Error("exported without the password")
		}
	}
	if ev := e.events()[0]; ev.Action != auditExport || !ev.Failed {
		t.Errorf("a wrong password is not in the log: %+v", ev)
	}

	var out struct{ Content string }
	if err := json.Unmarshal([]byte(e.manage(200, "POST", "/api/export", `{"password":"secret-password"}`)), &out); err != nil {
		t.Fatal(err)
	}
	if ev := e.events()[0]; ev.Action != auditExport || ev.Failed || ev.User != "admin" {
		t.Errorf("not in the log: %+v", ev)
	}
	dir := t.TempDir()
	to := openDB(t, dir)
	if from, _, err := to.Import([]byte(out.Content), "new", dir); err != nil || from != "ui" {
		t.Fatalf("%q %v", from, err)
	}
	if b, err := to.Get("cluster"); err != nil || !strings.Contains(string(b), "nas-password") {
		t.Errorf("%s %v", b, err)
	}
	if strings.Contains(out.Content, `"sessions"`) {
		t.Error("contains the logins")
	}

	// It needs the second factor if there is one.
	secret := newTOTPSecret()
	e.handler.Load().users.changeUser(firstAccount, func(_ *userState, u *user) error { u.TOTPSecret = secret; return nil })
	e.manage(400, "POST", "/api/export", `{"password":"secret-password"}`)
	e.manage(200, "POST", "/api/export", fmt.Sprintf(`{"password":"secret-password","code":%q}`, totp(secret, time.Now().Unix()/totpPeriod)))

	// Nobody else may, not even those who manage services.
	var added struct{ Password string }
	json.Unmarshal([]byte(e.manage(200, "POST", "/api/users", `{"name":"editor1","roles":["editor"]}`)), &added)
	if e.loginAs("editor1", added.Password) != 200 {
		t.Fatal("login")
	}
	if code, b := e.post("/api/account/password/skip", "{}"); code >= 300 {
		t.Fatal(code, b)
	}
	e.manage(403, "POST", "/api/export", fmt.Sprintf(`{"password":%q}`, added.Password))
}

func TestRestore(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	if err := e.db.Claim(); err != nil { // as when the program starts
		t.Fatal(err)
	}
	restarted := make(chan bool, 9)
	e.handler.Load().Restart = func() { restarted <- true }
	restore := func(want int, content, password string) string {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"content": content, "password": password})
		return e.manage(want, "POST", "/api/import", string(b))
	}
	restore(401, "{}", "secret-password")
	e.login()
	service := `{"name":"%s","type":"web","target":"http://10.0.0.9"}`
	e.manage(200, "POST", "/api/services", fmt.Sprintf(service, "kept"))
	b, err := e.db.Export("elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	good := string(b)
	e.manage(200, "POST", "/api/services", fmt.Sprintf(service, "later"))
	before, _ := e.db.All()

	restore(400, good, "wrong")
	if ev := e.events()[0]; ev.Action != auditImport || !ev.Failed {
		t.Errorf("a wrong password is not in the log: %+v", ev)
	}
	const head = `{"format":"hopgate-backup","version":1,"data":{`
	for _, bad := range []string{
		"", "junk", `{"a":1}`, strings.Replace(good, `"version": 1`, `"version": 9`, 1),
		head + `"users":"junk"}}`, head + `"oidc":[]}}`, head + `"ssh_host_keys":[]}}`, head + `"managed_ssh_host_keys":[]}}`,
		head + `"link_cert":"junk"}}`, head + `"cluster":{"services":[{"name":"x","type":"nonsense"}]}}}`,
	} {
		if out := restore(400, bad, "secret-password"); !strings.Contains(out, "备份文件无效") {
			t.Errorf("%s: %s", bad, out)
		}
	}
	if after, _ := e.db.All(); string(after["cluster"]) != string(before["cluster"]) || string(after["users"]) == "" {
		t.Error("changed by something useless")
	}
	if len(restarted) > 0 {
		t.Error("restarted")
	}

	// Larger than what other requests may be.
	good = strings.Replace(good, "{", "{"+strings.Repeat(" ", 1<<20), 1)
	var out struct{ Saved string }
	json.Unmarshal([]byte(restore(200, good, "secret-password")), &out)
	if saved, err := os.ReadFile(out.Saved); err != nil || !strings.Contains(string(saved), `"later"`) {
		t.Errorf("not saved before: %v", err)
	}
	if ev := e.events()[0]; ev.Action != auditImport || ev.Failed || !strings.Contains(ev.Detail, "elsewhere") {
		t.Errorf("not in the log: %+v", ev)
	}
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Error("no restart")
	}
	if b, _ := e.db.Get("cluster"); !strings.Contains(string(b), `"kept"`) || strings.Contains(string(b), `"later"`) {
		t.Errorf("restored %s", b)
	}
	// Until then the old data must not come back.
	e.manage(400, "POST", "/api/services", fmt.Sprintf(service, "undo"))
}
