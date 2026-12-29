package web

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

type userJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"` // local or oidc
	Self   bool   `json:"self"`
	Admin  bool   `json:"admin"` // given in the console
	// These are from single sign-on and as of the last login.
	ConfigAdmin bool     `json:"configAdmin"`
	Roles       []string `json:"roles"`
	OIDCRoles   []string `json:"oidcRoles"`
	MappedRoles []string `json:"mappedRoles"`
	Disabled    bool     `json:"disabled"`
	Issuer      string   `json:"issuer,omitempty"`
	// Stale users are of a provider that is no longer used.
	Stale     bool       `json:"stale"`
	TOTP      bool       `json:"totp"`
	LastLogin *time.Time `json:"lastLogin,omitempty"`
}

type roleJSON struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Permissions []permission `json:"permissions"`
	Builtin     bool         `json:"builtin"`
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, adminOnly) == nil {
		return
	}
	st, err := s.users.read()
	if err != nil {
		s.internalError(w, err)
		return
	}
	self := ""
	if sess := s.session(r); sess != nil {
		self = sess.account
	}
	out := struct {
		Users    []userJSON `json:"users"`
		Roles    []roleJSON `json:"roles"`
		Password bool       `json:"password"` // whether local users can log in
	}{Users: []userJSON{}, Roles: []roleJSON{}, Password: s.users.password}
	for _, r := range st.Roles {
		out.Roles = append(out.Roles, roleJSON{r.Name, r.Description, r.allows(), isBuiltin(r.Name)})
	}
	for _, u := range st.Users {
		j := userJSON{
			ID: u.ID, Name: u.Name, Source: "local", Self: u.ID == self, Admin: u.Admin, ConfigAdmin: u.OIDCAdmin,
			Roles: append([]string{}, u.Roles...), OIDCRoles: append([]string{}, u.OIDCRoles...), MappedRoles: append([]string{}, u.MappedRoles...), Disabled: u.Disabled, TOTP: u.TOTPSecret != "",
		}
		if u.oidc() {
			j.Source, j.Stale = "oidc", !s.users.current(u)
			j.Issuer, _, _ = strings.Cut(strings.TrimPrefix(u.ID, oidcAccount), " ")
		}
		if !u.LastLogin.IsZero() {
			j.LastLogin = &u.LastLogin
		}
		out.Users = append(out.Users, j)
	}
	writeJSON(w, http.StatusOK, out)
}

type userRequest struct {
	Name     string
	Admin    bool
	Roles    []string
	Disabled bool

	// Of the administrator, see Server.confirm:
	Password, Code string
}

var errSelf = errors.New("不允许对当前账号执行此操作，请联系其他管理员")

// userRoutes are for administrators. Which user it is about is in ?id=, as ids
// from single sign-on may contain anything.
func (s *Server) userRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/users", s.handleUsers)
	mux.HandleFunc("GET /api/roles", s.handleRoleNames)
	mux.HandleFunc("POST /api/users", manage(s, adminOnly, auditUserAdd, s.addUser))

	// Changes end the sessions of the user, who has to log in again. Doing it to
	// oneself would be a trap, so there is always at least one administrator left.
	//
	// Those that need it have to be confirmed, as they would let somebody with a
	// stolen login come back.
	change := func(action string, confirm func(u *user, in userRequest) bool, f func(st *userState, u *user, in userRequest, e *auditEvent) (any, error)) http.HandlerFunc {
		return manage(s, adminOnly, action, func(r *http.Request, in userRequest, e *auditEvent) (out any, err error) {
			id := r.URL.Query().Get("id")
			u, err := s.users.get(id)
			if err != nil {
				return nil, err
			}
			confirmed := confirm(u, in)
			if confirmed {
				e.Detail = "用户 " + u.Name
				if err := s.confirmManage(r, in, *e); err != nil {
					return nil, err
				}
			}
			s.logins.Lock()
			defer s.logins.Unlock()
			sess := s.session(r) // another administrator may have ended it by now
			if sess == nil {
				return nil, errors.New("登录已过期")
			}
			if id == sess.account {
				return nil, errSelf
			}
			err = s.users.changeUser(id, func(st *userState, u *user) error {
				if !confirmed && confirm(u, in) { // has just changed
					return errors.New("用户信息已变更，请刷新页面后重试")
				}
				e.Detail = "用户 " + u.Name
				if out, err = f(st, u, in, e); err == nil && !s.users.hasAdmin(st) {
					err = errors.New("须至少保留一个可登录的管理员")
				}
				return err
			})
			if err == nil {
				s.auth.userChanged(id)
			}
			return out, err
		})
	}
	always := func(*user, userRequest) bool { return true }
	never := func(*user, userRequest) bool { return false }
	local := func(u *user) error {
		if u.oidc() {
			return errors.New("单点登录用户的密码与两步验证由身份提供商管理")
		}
		return nil
	}
	mux.HandleFunc("PUT /api/users", change(auditUserEdit, func(u *user, in userRequest) bool { return in.Admin && !u.Admin }, func(st *userState, u *user, in userRequest, e *auditEvent) (any, error) {
		roles, err := st.checkRoles(in.Roles)
		if err != nil {
			return nil, err
		}
		before := describeRoles(u.Admin, u.Roles)
		u.Admin, u.Roles = in.Admin, roles
		e.Detail += fmt.Sprintf("，角色由 %s 改为 %s", before, describeRoles(u.Admin, u.Roles))
		return nil, nil
	}))
	mux.HandleFunc("PUT /api/users/disabled", change(auditUserOff, never, func(_ *userState, u *user, in userRequest, e *auditEvent) (any, error) {
		if u.Disabled = in.Disabled; !in.Disabled {
			e.Action = auditUserOn
		}
		return nil, nil
	}))
	mux.HandleFunc("POST /api/users/password", change(auditUserPassword, always, func(_ *userState, u *user, _ userRequest, _ *auditEvent) (any, error) {
		if err := local(u); err != nil {
			return nil, err
		}
		return u.newPassword()
	}))
	mux.HandleFunc("DELETE /api/users/totp", change(auditUserTOTP, always, func(_ *userState, u *user, _ userRequest, _ *auditEvent) (any, error) {
		u.TOTPSecret = ""
		return nil, local(u)
	}))
	mux.HandleFunc("DELETE /api/users", change(auditUserRemove, never, func(st *userState, u *user, _ userRequest, _ *auditEvent) (any, error) {
		st.Users = slices.DeleteFunc(st.Users, func(x *user) bool { return x == u })
		return nil, nil
	}))

	mux.HandleFunc("POST /api/roles", manage(s, adminOnly, auditRoleAdd, func(_ *http.Request, in role, e *auditEvent) (any, error) {
		if err := in.check(); err != nil {
			return nil, err
		}
		e.Detail = in.describe()
		return nil, s.users.change(func(st *userState) error {
			if st.hasRole(in.Name) {
				return errors.New("角色名称已存在")
			}
			st.Roles = append(st.Roles, in)
			return nil
		})
	}))
	mux.HandleFunc("PUT /api/roles", manage(s, adminOnly, auditRoleEdit, s.changeRole))
	mux.HandleFunc("DELETE /api/roles", manage(s, adminOnly, auditRoleRemove, s.removeRole))
}

func (s *Server) confirmManage(r *http.Request, in userRequest, e auditEvent) error {
	sess := s.session(r)
	if sess == nil {
		return errors.New("登录已过期")
	}
	return s.confirm(r, sess, in.Password, in.Code, e)
}

func (r *role) describe() string {
	out := "角色 " + r.Name
	if r.Description != "" {
		out += "，说明 " + r.Description
	}
	return out + "，权限：" + describePermissions(r.Permissions)
}

// changeRole ends the sessions of users whose permissions change with it.
func (s *Server) changeRole(_ *http.Request, in role, e *auditEvent) (any, error) {
	if err := in.check(); err != nil {
		return nil, err
	}
	e.Detail = in.describe()
	s.logins.Lock()
	defer s.logins.Unlock()
	var affected []string
	err := s.users.change(func(st *userState) error {
		i := slices.IndexFunc(st.Roles, func(r role) bool { return r.Name == in.Name })
		if i < 0 {
			return errNoRole
		}
		if !slices.Equal(st.Roles[i].allows(), in.Permissions) {
			for _, u := range st.Users {
				roles := u.allRoles()
				if (slices.Contains(roles, in.Name) || in.Name == defaultRole && len(roles) == 0) && !u.isAdmin() {
					affected = append(affected, u.ID)
				}
			}
		}
		st.Roles[i] = in
		return nil
	})
	if err == nil {
		for _, id := range affected {
			s.auth.userChanged(id)
		}
	}
	return nil, err
}

var errNoRole = errors.New("角色不存在，可能已被删除")

// removeRole takes a role from everybody. Services keep the name: without it
// they might be open to all.
func (s *Server) removeRole(r *http.Request, _ struct{}, e *auditEvent) (any, error) {
	name := r.URL.Query().Get("name")
	e.Detail = "角色 " + name
	s.logins.Lock()
	defer s.logins.Unlock()
	var had []string
	err := s.users.change(func(st *userState) error {
		if !st.hasRole(name) {
			return errNoRole
		}
		if isBuiltin(name) {
			return errors.New("内置角色不可删除")
		}
		if o := s.oidc.Load(); o != nil && slices.Contains(slices.Collect(maps.Values(o.cfg.RoleMapping)), name) {
			return errors.New("该角色已用于单点登录的角色映射，请先移除对应的映射")
		}
		// Without any role, users may do more than with a very weak one.
		i := slices.IndexFunc(st.Roles, func(r role) bool { return r.Name == name })
		if allows := st.Roles[i].allows(); slices.ContainsFunc(st.permissions(&user{}), func(p permission) bool { return !slices.Contains(allows, p) }) {
			var only []string
			for _, u := range st.Users {
				if len(u.Roles) == 1 && u.Roles[0] == name && len(u.MappedRoles) == 0 && !u.isAdmin() {
					only = append(only, u.Name)
				}
			}
			if len(only) > 0 {
				return errors.New("以下用户仅分配了该角色，删除后其权限将扩大，请先为其分配其他角色：" + strings.Join(only, "、"))
			}
		}
		st.Roles = slices.DeleteFunc(st.Roles, func(r role) bool { return r.Name == name })
		for _, u := range st.Users {
			if i := slices.Index(u.Roles, name); i >= 0 {
				u.Roles = slices.Delete(u.Roles, i, i+1)
				if !u.isAdmin() { // makes no difference to administrators
					had = append(had, u.ID)
				}
			}
		}
		return nil
	})
	if err == nil {
		for _, id := range had {
			s.auth.userChanged(id)
		}
	}
	return nil, err
}

var userName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]{0,63}$`)

func (s *Server) addUser(r *http.Request, in userRequest, e *auditEvent) (out any, err error) {
	if !s.users.password {
		return nil, errors.New("密码登录已禁用，无法添加本地用户")
	}
	name := strings.TrimSpace(in.Name)
	if !userName.MatchString(name) {
		return nil, errors.New("用户名最多 64 个字符，仅可包含文字、数字及 . _ -，且须以文字或数字开头")
	}
	if in.Admin {
		e.Detail = "用户 " + name
		if err := s.confirmManage(r, in, *e); err != nil {
			return nil, err
		}
	}
	err = s.users.change(func(st *userState) error {
		if st.named(name) != nil {
			return errors.New("用户名已存在")
		}
		roles, err := st.checkRoles(in.Roles)
		if err != nil {
			return err
		}
		u := &user{ID: methodPassword + ":" + rand.Text(), Name: name, Admin: in.Admin, Roles: roles, Created: time.Now()}
		if out, err = u.newPassword(); err != nil {
			return err
		}
		st.Users = append(st.Users, u)
		e.Detail = "用户 " + name + "，角色 " + describeRoles(u.Admin, u.Roles)
		return nil
	})
	return out, err
}

// newPassword sets a random one, which the administrator passes on. The user is
// asked to replace it at the next login.
func (u *user) newPassword() (any, error) {
	p := randomPassword()
	hash, err := bcrypt.GenerateFromPassword([]byte(p), bcryptCost)
	u.PasswordHash, u.IsInitial = string(hash), true
	return map[string]string{"password": p}, err
}

func (st *userState) checkRoles(names []string) ([]string, error) {
	out := slices.Compact(slices.Sorted(slices.Values(names)))
	for _, n := range out {
		if !st.hasRole(n) {
			return nil, fmt.Errorf("角色 %q 不存在，可能已被删除", n)
		}
	}
	return out, nil
}

func (r *role) check() error {
	r.Name, r.Description = strings.TrimSpace(r.Name), strings.TrimSpace(r.Description)
	switch {
	case r.Name == "" || utf8.RuneCountInString(r.Name) > 64 || strings.ContainsAny(r.Name, ",，、\r\n\t"):
		return errors.New("角色名称为 1 到 64 个字符，不能包含逗号和顿号")
	case strings.EqualFold(r.Name, adminRole):
		return errors.New("“admin”为内置角色，请使用其他名称")
	case utf8.RuneCountInString(r.Description) > 200:
		return errors.New("说明最多 200 个字符")
	}
	var err error
	r.Permissions, err = checkPermissions(r.Permissions)
	return err
}

func describeRoles(admin bool, roles []string) string {
	if admin {
		roles = append([]string{adminRole}, roles...)
	}
	if len(roles) == 0 {
		return "无"
	}
	return strings.Join(roles, "、")
}
