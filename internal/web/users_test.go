package web

import (
	"encoding/json"
	"errors"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

// browser is another one on the same server.
func (e *env) browser() *env {
	o := &env{t: e.t, base: e.base, con: e.con, uiAddr: e.uiAddr, dataDir: e.dataDir, db: e.db}
	c := *e.client
	c.Jar, _ = cookiejar.New(nil)
	o.client = &c
	return o
}

func (e *env) loginAs(name, password string) int {
	b, _ := json.Marshal(map[string]string{"username": name, "password": password})
	code, _ := e.post("/api/login", string(b))
	return code
}

func (e *env) users() map[string]userJSON {
	e.t.Helper()
	var out struct{ Users []userJSON }
	_, b := e.get(e.con + "/api/users")
	if err := json.Unmarshal([]byte(b), &out); err != nil {
		e.t.Fatalf("%v: %s", err, b)
	}
	m := map[string]userJSON{}
	for _, u := range out.Users {
		m[u.Name] = u
	}
	return m
}

func (e *env) sees(service string) bool {
	_, b := e.get(e.con + "/api/clusters")
	return strings.Contains(b, `"name":"`+service+`"`)
}

func (e *env) loggedOut() bool {
	resp, _ := e.get(e.con + "/api/me")
	return resp.StatusCode == 401
}

func TestUsers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	if err := e.remote.AddService(config.Service{Name: "secret", Type: "web", Target: e.plain.URL, AllowedRoles: []string{"dev"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.ui.Service("office", "secret") != nil })
	e.login()

	e.manage(400, "POST", "/api/users", `{"name":"li","roles":["dev"]}`) // no such role yet
	all, _ := json.Marshal(usage)
	e.manage(200, "POST", "/api/roles", `{"name":" dev ","description":"开发","permissions":`+string(all)+`}`)
	for _, bad := range []string{`{"name":"dev"}`, `{"name":"Admin"}`, `{"name":"a,b"}`, `{"name":""}`} {
		e.manage(400, "POST", "/api/roles", bad)
	}
	initial := func(b string) string {
		t.Helper()
		var out struct{ Password string }
		if json.Unmarshal([]byte(b), &out); len(out.Password) < 16 {
			t.Fatalf("password in %s", b)
		}
		return out.Password
	}
	pw := initial(e.manage(200, "POST", "/api/users", `{"name":"li","roles":["dev"]}`))
	for _, bad := range []string{`{"name":"LI"}`, `{"name":"Admin"}`, `{"name":"a b"}`, `{"name":"a@b"}`} {
		e.manage(400, "POST", "/api/users", bad)
	}
	id := e.users()["li"].ID
	at := func(p string) string { return p + "?id=" + url.QueryEscape(id) }

	li := e.browser()
	if li.loginAs("li", "wrong") != 401 || li.loginAs("nobody", pw) != 401 || li.loginAs("li", pw) != 200 {
		t.Fatal("login")
	}
	if _, b := li.get(li.con + "/api/me"); !strings.Contains(b, `"askChangePassword":true`) || !strings.Contains(b, `"admin":false`) {
		t.Errorf("me: %s", b)
	}
	if code, b := li.post("/api/account/password", `{"password":"`+pw+`","newPassword":"long-enough-1"}`); code != 204 {
		t.Fatal(code, b)
	}
	if e.loggedOut() {
		t.Error("a user's new password logged out somebody else")
	}
	if !li.sees("secret") {
		t.Error("the role gives no access")
	}
	// Nothing of this is for users without the right.
	for _, r := range [][2]string{{"POST", "/api/users"}, {"PUT", at("/api/users")}, {"PUT", at("/api/users/disabled")}, {"POST", at("/api/users/password")}, {"DELETE", at("/api/users/totp")}, {"DELETE", at("/api/users")}, {"POST", "/api/roles"}, {"PUT", "/api/roles"}, {"DELETE", "/api/roles?name=dev"}} {
		li.manage(403, r[0], r[1], `{"name":"x","admin":true}`)
	}
	for _, p := range []string{"/api/users", "/api/audit"} {
		if resp, _ := li.get(li.con + p); resp.StatusCode != 403 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}

	// Every change applies at once.
	e.manage(200, "PUT", at("/api/users"), `{"roles":[]}`)
	if !li.loggedOut() || li.loginAs("li", "long-enough-1") != 200 || li.sees("secret") || !li.sees("app") {
		t.Error("after losing the role")
	}
	e.manage(200, "PUT", at("/api/users"), `{"admin":true,"password":"secret-password"}`)
	if li.loginAs("li", "long-enough-1") != 200 || !li.sees("secret") || len(li.users()) != 2 {
		t.Error("after becoming an administrator")
	}
	li.manage(400, "DELETE", at("/api/users"), `{}`) // oneself
	li.manage(400, "PUT", at("/api/users"), `{}`)    //
	li.manage(400, "PUT", at("/api/users/disabled"), `{"disabled":true}`)
	e.manage(200, "PUT", at("/api/users/disabled"), `{"disabled":true}`)
	if !li.loggedOut() || li.loginAs("li", "long-enough-1") != 403 || li.loginAs("li", "wrong") != 401 {
		t.Error("after being disabled")
	}
	e.manage(200, "PUT", at("/api/users/disabled"), `{"disabled":false}`)
	pw = initial(e.manage(200, "POST", at("/api/users/password"), `{"password":"secret-password"}`))
	if li.loginAs("li", "long-enough-1") != 401 || li.loginAs("li", pw) != 200 {
		t.Error("after a password reset")
	}

	// 2FA of one user has nothing to do with that of others.
	us := e.handler.Load().users
	if err := us.changeUser(id, func(_ *userState, u *user) error { u.TOTPSecret = newTOTPSecret(); return nil }); err != nil {
		t.Fatal(err)
	}
	if li.loginAs("li", pw) != 202 || !e.users()["li"].TOTP || e.users()["admin"].TOTP {
		t.Error("2FA")
	}
	e.manage(200, "DELETE", at("/api/users/totp"), `{"password":"secret-password"}`)
	if li.loginAs("li", pw) != 200 {
		t.Error("after a reset of 2FA")
	}

	// Removing a role takes it from users, but doesn't open services to all.
	e.manage(200, "PUT", at("/api/users"), `{"roles":["dev"]}`)
	li.loginAs("li", pw)
	e.manage(200, "DELETE", "/api/roles?name=dev", `{}`)
	if !li.loggedOut() || len(e.users()["li"].Roles) != 0 || len(e.ui.Service("office", "secret").AllowedRoles) != 1 {
		t.Error("after removing the role")
	}
	e.manage(400, "DELETE", "/api/roles?name=dev", `{}`)

	li.loginAs("li", pw)
	e.manage(200, "DELETE", at("/api/users"), `{}`)
	if !li.loggedOut() || li.loginAs("li", pw) != 401 {
		t.Error("after being removed")
	}
	e.manage(400, "PUT", at("/api/users"), `{}`)
	e.manage(200, "POST", "/api/users", `{"name":"li"}`)
	if e.users()["li"].ID == id {
		t.Error("a new user would get the recordings of the old one")
	}

	want := map[string]bool{auditUserAdd: true, auditUserEdit: true, auditUserOn: true, auditUserOff: true, auditUserRemove: true, auditUserPassword: true, auditUserTOTP: true, auditRoleAdd: true, auditRoleRemove: true}
	for _, ev := range e.events() {
		if strings.Contains(ev.Detail, pw) {
			t.Error("password in the log")
		}
		if want[ev.Action] && ev.User == "admin" && ev.Detail != "" {
			delete(want, ev.Action)
		}
	}
	if len(want) > 0 {
		t.Errorf("not in the log: %v", want)
	}
}

func TestOldAccount(t *testing.T) {
	t.Parallel()
	db := openDB(t, t.TempDir())
	hash, _ := bcrypt.GenerateFromPassword([]byte("old-password"), bcryptCost)
	b, _ := json.Marshal(map[string]any{"username": "admin", "password_hash": string(hash), "default_password": false, "totp_secret": newTOTPSecret()})
	if err := db.Put(store.OldAccount, b); err != nil {
		t.Fatal(err)
	}
	us, err := openUsers(db, true, func() string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.login("admin", "old-password", ""); !errors.Is(err, errNeedCode) {
		t.Errorf("login: %v", err)
	}
	if u, err := us.get(firstAccount); err != nil || !u.Admin || u.IsInitial {
		t.Errorf("%+v %v", u, err)
	}
	// The reset is for one account.
	us.change(func(st *userState) error {
		st.Users = append(st.Users, &user{ID: "password:x", Name: "li", PasswordHash: string(hash)})
		st.user(firstAccount).Disabled = true
		return nil
	})
	pw, err := ResetAccount(db)
	if err != nil {
		t.Fatal(err)
	}
	if u, err := us.login("admin", pw, ""); err != nil || !u.IsInitial || len(pw) < 16 {
		t.Errorf("after the reset: %+v %v", u, err)
	}
	if _, err := us.login("li", "old-password", ""); err != nil {
		t.Errorf("other user after the reset: %v", err)
	}
}

func TestUsersOIDC(t *testing.T) {
	t.Parallel()
	issuer := "https://a.example"
	us, err := openUsers(openDB(t, t.TempDir()), false, func() string { return issuer })
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := us.read(); len(st.Users) != 0 {
		t.Error("default login although passwords are off")
	}
	id := identity{issuer: issuer, subject: "a/b c", name: "li", roles: []string{"ops", adminRole}}
	u, saved, err := us.loginOIDC(id, nil, false)
	if err != nil || saved != nil || u.isAdmin() {
		t.Fatalf("%+v %v %v", u, saved, err)
	}
	us.changeUser(u.ID, func(_ *userState, u *user) error { u.Roles = []string{"dev"}; return nil })
	id.name, id.roles = "li2", nil
	if u, _, _ := us.loginOIDC(id, nil, true); u.Name != "li2" || len(u.Roles) != 1 || len(u.OIDCRoles) != 0 || !u.isAdmin() {
		t.Errorf("second login: %+v", u)
	}
	st, _ := us.read()
	if !us.hasAdmin(st) {
		t.Error("an administrator by the config file counts")
	}
	other := id
	other.issuer = "https://b.example"
	if o, _, _ := us.loginOIDC(other, nil, false); o.ID == u.ID || len(o.Roles) != 0 {
		t.Errorf("same subject at another provider: %+v", o)
	}
	us.change(func(st *userState) error { st.Users = st.Users[:1]; return nil })
	issuer = "https://b.example"
	if us.hasAdmin(st) {
		t.Error("an administrator who cannot log in any more counts")
	}
	issuer = "https://a.example"
	us.changeUser(u.ID, func(_ *userState, u *user) error { u.Disabled = true; return nil })
	if _, _, err := us.loginOIDC(id, nil, true); !errors.Is(err, errDisabled) {
		t.Errorf("disabled: %v", err)
	}
	if st, _ = us.read(); us.hasAdmin(st) || len(st.Users) != 1 {
		t.Error("disabled administrator counts")
	}
}
