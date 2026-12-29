package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readPost guards a state-changing request and decodes its body.
func (s *Server) readPost(w http.ResponseWriter, r *http.Request, in any) bool {
	if !s.sameOrigin(r) {
		http.Error(w, "请通过 public_url 所配置的地址访问", http.StatusForbidden)
		return false
	}
	limit := int64(64 << 10)
	if _, ok := in.(*importRequest); ok {
		limit = maxImport
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// handleLoginOptions tells the login page what to offer.
func (s *Server) handleLoginOptions(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Password bool   `json:"password"`
		OIDC     string `json:"oidc,omitempty"` // button label
	}{Password: s.users.password}
	if o := s.oidc.Load(); o != nil {
		out.OIDC = o.cfg.Label
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password, Code string }
	if !s.readPost(w, r, &in) {
		return
	}
	if !s.users.password {
		http.Error(w, "密码登录已禁用", http.StatusForbidden)
		return
	}
	if !s.auth.allow(r) || !s.auth.allowName(r, in.Username) {
		http.Error(w, "尝试次数过多，请稍后再试", http.StatusTooManyRequests)
		return
	}
	s.logins.RLock()
	defer s.logins.RUnlock()
	u, err := s.users.login(in.Username, in.Password, in.Code)
	switch {
	case errors.Is(err, errNeedCode):
		writeJSON(w, http.StatusAccepted, map[string]bool{"needCode": true})
		return
	case errors.Is(err, errDisabled):
		s.audit.add(auditEvent{Action: auditLoginFailed, Failed: true, User: u.Name, Account: u.ID, Remote: clientIP(r), Detail: "账号已停用"})
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	case errors.Is(err, errBadLogin), errors.Is(err, errBadCode), errors.Is(err, errManyCodes):
		s.log.Warn("failed login", "remote", clientIP(r), "err", err)
		if s.audit.failures.Allow() {
			// Without the name, which may be a password typed into the wrong field.
			s.audit.add(auditEvent{Action: auditLoginFailed, Failed: true, Remote: clientIP(r), Detail: err.Error()})
		}
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	case err != nil:
		s.internalError(w, err)
		return
	}
	s.auth.remember(r, in.Username)
	if err := s.users.loggedIn(u.ID); err != nil { // a full disk must not lock out the administrator
		s.log.Error("cannot save the time of the login", "err", err)
	}
	sess := s.newSession(u)
	sess.askChange = u.IsInitial
	s.startSession(w, r, sess)
	writeJSON(w, http.StatusOK, map[string]string{"token": sess.token})
}

// newSession is what a user may do as of now.
func (s *Server) newSession(u *user) *session {
	sess := &session{user: u.Name, method: methodPassword, account: u.ID, roles: u.Roles, admin: u.Admin, permissions: s.users.permissions(u), credential: s.credential(u)}
	if u.oidc() {
		sess.method, sess.roles, sess.admin = methodOIDC, u.allRoles(), u.isAdmin()
	}
	return sess
}

// credential changes with what lets a user log in. A login from before does not
// outlast a restart.
func (s *Server) credential(u *user) string {
	if !u.oidc() {
		return digest(u.PasswordHash, u.TOTPSecret)
	}
	o := s.oidc.Load()
	if o == nil {
		return ""
	}
	b, _ := json.Marshal(o.cfg)
	return digest(string(b))
}

// restoreSession continues a login from before a restart, if it would still be
// possible.
func (s *Server) restoreSession(old savedSession) *session {
	u, err := s.users.get(old.Account)
	if err != nil || u.Disabled || old.Credential == "" || s.credential(u) != old.Credential {
		return nil
	}
	if u.oidc() && !s.users.current(u) || !u.oidc() && !s.users.password {
		return nil
	}
	return s.newSession(u)
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.log.Error("request failed", "err", err)
	http.Error(w, "服务器内部错误，请查看日志", http.StatusInternalServerError)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, sess *session) {
	s.auth.logout(s.cookie(r, sessionCookie)) // of whoever used this browser before
	s.setCookie(w, sessionCookie, s.auth.add(sess), int(sessionMax.Seconds()))
	s.setCookie(w, targetCookie, "", -1) // a selection lasts as long as the login
	s.log.Info("login", "user", sess.user, "method", sess.method, "remote", clientIP(r))
	s.note(r, sess, auditEvent{Action: auditLogin, Detail: map[string]string{methodPassword: "账号密码", methodOIDC: "单点登录"}[sess.method]})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if sess := s.cookieSession(r); sess != nil {
		s.note(r, sess, auditEvent{Action: auditLogout})
	}
	s.auth.logout(s.cookie(r, sessionCookie))
	s.setCookie(w, sessionCookie, "", -1)
	s.setCookie(w, targetCookie, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess := s.anySession(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out := struct {
		Username  string `json:"username"`
		Method    string `json:"method"`
		AskChange bool   `json:"askChangePassword"`
		TOTP      bool   `json:"totp"`
		Admin     bool   `json:"admin"`
		// Permissions are listed for administrators, too.
		Permissions []permission `json:"permissions"`
		Cluster     string       `json:"cluster"`
		ExpiresIn   int          `json:"expiresIn"` // seconds
		Renewable   bool         `json:"renewable"`
	}{Username: sess.user, Method: sess.method, Admin: sess.admin, Cluster: s.cluster.Name(), AskChange: s.auth.askChange(sess)}
	out.Permissions = []permission{}
	for _, d := range permissions {
		if sess.can(d.id) {
			out.Permissions = append(out.Permissions, d.id)
		}
	}
	left, more := sess.left()
	out.ExpiresIn, out.Renewable = int(left.Seconds()), more
	if sess.method == methodPassword {
		u, err := s.users.get(sess.account)
		if errors.Is(err, errNoUser) { // somebody has changed the file
			s.auth.userChanged(sess.account)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err != nil {
			s.internalError(w, err)
			return
		}
		out.TOTP = u.TOTPSecret != ""
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRenew is for users who are there but only watch. The request itself
// counts as activity.
func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	if !s.readPost(w, r, &struct{}{}) {
		return
	}
	if s.session(r) == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// confirmTime is how recently users of single sign-on must have logged in for
// what others have to confirm with their password.
const confirmTime = 10 * time.Minute

// proof is what users enter for confirm.
type proof struct{ Password, Code string }

// confirm checks once more that it is really the user, before something that
// a stolen login must not be enough for. e is noted if it is not.
func (s *Server) confirm(r *http.Request, sess *session, password, code string, e auditEvent) error {
	if sess.method != methodPassword {
		if s.auth.age(sess) > confirmTime {
			return errors.New("此操作须在登录后 10 分钟内执行，请重新登录后再试")
		}
		return nil
	}
	if !s.auth.allowConfirm(r, sess.account) {
		return errors.New("尝试次数过多，请稍后再试")
	}
	err := s.users.confirm(sess.account, password, code)
	if err != nil && !errors.Is(err, errNeedCode) {
		e.Failed, e.Result = true, err.Error()
		s.note(r, sess, e)
	}
	return err
}

// accountRequest is the body of all requests that change the account.
type accountRequest struct{ Password, NewPassword, Code string }

// accountHandler wraps what users change about their own account. They all need the current
// password, whose guesses are limited like logins.
func (s *Server) accountHandler(action string, f func(sess *session, in accountRequest) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in accountRequest
		if !s.readPost(w, r, &in) {
			return
		}
		sess := s.anySession(r)
		if sess == nil || sess.method != methodPassword {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !s.auth.allowConfirm(r, sess.account) {
			http.Error(w, "尝试次数过多，请稍后再试", http.StatusTooManyRequests)
			return
		}
		// Until the sessions with the old password have ended, nobody else can
		// begin one with it.
		s.logins.Lock()
		defer s.logins.Unlock()
		if err := f(sess, in); err != nil {
			if errors.Is(err, errBadPassword) || errors.Is(err, errBadCode) {
				s.note(r, sess, auditEvent{Action: action, Failed: true, Result: err.Error()})
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if u, err := s.users.get(sess.account); err == nil {
			s.auth.credentialChanged(sess, s.credential(u))
		}
		s.note(r, sess, auditEvent{Action: action})
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) changePassword(sess *session, in accountRequest) error {
	if err := s.users.changePassword(sess.account, in.Password, in.NewPassword); err != nil {
		return err
	}
	s.auth.passwordChanged(sess)
	s.log.Info("password changed", "user", sess.user)
	return nil
}

// endReplaced ends logins with a password that was replaced on the command line,
// or by a change of the database.
func (s *Server) endReplaced() {
	s.logins.Lock()
	defer s.logins.Unlock()
	if !s.auth.any() {
		return
	}
	st, err := s.users.read()
	if err != nil {
		return // will be tried again
	}
	s.auth.endReplaced(func(account string) string {
		if u := st.user(account); u != nil {
			return s.credential(u)
		}
		return ""
	})
}

func (s *Server) handleSkipChange(w http.ResponseWriter, r *http.Request) {
	if !s.readPost(w, r, &struct{}{}) {
		return
	}
	sess := s.anySession(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.auth.skipChange(sess)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) enableTOTP(sess *session, in accountRequest) error {
	secret := s.auth.pendingTOTP(sess, "")
	if secret == "" {
		return errors.New("请重新扫描二维码")
	}
	if err := s.users.enableTOTP(sess.account, in.Password, secret, in.Code); err != nil {
		return err
	}
	s.log.Info("2FA enabled", "user", sess.user)
	return nil
}

func (s *Server) disableTOTP(sess *session, in accountRequest) error {
	if err := s.users.disableTOTP(sess.account, in.Password, in.Code); err != nil {
		return err
	}
	s.log.Info("2FA disabled", "user", sess.user)
	return nil
}

// handleTOTPSetup proposes a secret. It takes effect once a code proves that
// the user's app has it.
func (s *Server) handleTOTPSetup(w http.ResponseWriter, r *http.Request) {
	if !s.readPost(w, r, &struct{}{}) {
		return
	}
	sess := s.session(r)
	if sess == nil || sess.method != methodPassword {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	secret := s.auth.pendingTOTP(sess, newTOTPSecret())
	writeJSON(w, http.StatusOK, map[string]string{
		"secret": secret, "uri": totpURI(secret, sess.user, s.public.Hostname()),
	})
}
