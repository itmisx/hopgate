package web

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/itmisx/hopgate/internal/config"
)

const (
	oidcCookie   = "hopgate_oidc"
	oidcLoginTTL = 10 * time.Minute
)

type oidcLogin struct {
	cfg      *config.OIDC
	redirect string
	client   *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
}

// oidcState remembers a login in progress in a cookie of the user's browser,
// which also ties the callback to the browser that started it.
type oidcState struct{ State, Nonce, Verifier, Next string }

// discover asks the provider for its endpoints. It is done on first use and
// retried after failures, so the provider may be down while we start.
func (o *oidcLogin) discover() (*oidc.Provider, *oauth2.Config, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider == nil {
		// Not a request's context: the provider keeps it to refresh its keys.
		p, err := oidc.NewProvider(oidc.ClientContext(context.Background(), o.client), o.cfg.Issuer)
		if err != nil {
			return nil, nil, err
		}
		o.provider = p
	}
	var meta struct {
		AuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := o.provider.Claims(&meta); err != nil {
		return nil, nil, err
	}
	ep := o.provider.Endpoint()
	ep.AuthStyle = oauth2.AuthStyleInHeader // the default if nothing is announced
	if len(meta.AuthMethods) > 0 && !slices.Contains(meta.AuthMethods, "client_secret_basic") {
		ep.AuthStyle = oauth2.AuthStyleInParams
	}
	return o.provider, &oauth2.Config{
		ClientID: o.cfg.ClientID, ClientSecret: o.cfg.ClientSecret, Endpoint: ep,
		RedirectURL: o.redirect, Scopes: append([]string{oidc.ScopeOpenID}, o.cfg.Scopes...),
	}, nil
}

// handleOIDCLogin may also be the entry address registered at the provider.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !strings.EqualFold(r.Host, s.public.Host) {
		// The provider returns to the public address, which needs our cookie.
		http.Redirect(w, r, s.public.String()+consolePath+strings.TrimPrefix(r.URL.RequestURI(), "/"), http.StatusFound)
		return
	}
	o := s.oidc.Load()
	if o == nil {
		s.oidcFailed(w, r, "unavailable", errors.New("single sign-on is not in use"))
		return
	}
	_, oc, err := o.discover()
	if err != nil {
		s.oidcFailed(w, r, "unavailable", err)
		return
	}
	st := oidcState{
		State: rand.Text(), Nonce: rand.Text(), Verifier: oauth2.GenerateVerifier(),
		Next: cmp.Or(r.URL.Query().Get("next"), consolePath),
	}
	b, _ := json.Marshal(st)
	if len(b) > 3000 { // beyond what a cookie can hold
		st.Next = consolePath
		b, _ = json.Marshal(st)
	}
	s.setCookie(w, oidcCookie, base64.RawURLEncoding.EncodeToString(b), int(oidcLoginTTL.Seconds()))
	http.Redirect(w, r, oc.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	o := s.oidc.Load()
	if o == nil {
		s.oidcFailed(w, r, "unavailable", errors.New("single sign-on is not in use"))
		return
	}
	var st oidcState
	b, _ := base64.RawURLEncoding.DecodeString(s.cookie(r, oidcCookie))
	_ = json.Unmarshal(b, &st)
	s.setCookie(w, oidcCookie, "", -1)
	q := r.URL.Query()
	if st.State == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 {
		s.oidcFailed(w, r, "expired", errors.New("state does not match"))
		return
	}
	if e := q.Get("error"); e != "" {
		code := "failed"
		switch e {
		case "login_required", "interaction_required":
			code = "login_required"
		case "access_denied":
			code = "denied"
		}
		s.oidcFailed(w, r, code, fmt.Errorf("provider answered %q: %q", e, q.Get("error_description")))
		return
	}
	// Anybody can get here with a made-up state and make us ask the provider.
	if !s.auth.limit("oidc from "+network(r), 3*time.Second, 30) {
		s.oidcFailed(w, r, "failed", errors.New("too many attempts"))
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), o.client), 20*time.Second)
	defer cancel()
	id, err := o.identify(ctx, q.Get("code"), st)
	if err != nil {
		s.oidcFailed(w, r, "failed", err)
		return
	}
	s.logins.RLock()
	defer s.logins.RUnlock()
	if s.oidc.Load() != o {
		s.oidcFailed(w, r, "expired", errors.New("the settings have changed during the login"))
		return
	}
	if !o.allowed(id) {
		account := oidcID(id.issuer, id.subject)
		// Neither may they go on where they are still logged in from before.
		if err := s.users.refuseOIDC(account, id.roles); err != nil {
			s.log.Error("cannot save the roles of a refused user", "err", err)
		}
		s.auth.userChanged(account)
		s.audit.add(auditEvent{Action: auditLoginFailed, Failed: true, User: id.name, Account: account, Remote: clientIP(r), Detail: "单点登录：未匹配角色映射，身份提供商返回的角色：" + listed(id.roles)})
		s.oidcFailed(w, r, "denied", fmt.Errorf("subject %q with roles %q is not allowed by the configuration", id.subject, id.roles))
		return
	}
	u, saved, err := s.users.loginOIDC(id, o.mapped(id), o.isAdmin(id))
	if err != nil {
		code := "failed"
		if errors.Is(err, errDisabled) {
			code = "disabled"
			s.audit.add(auditEvent{Action: auditLoginFailed, Failed: true, User: id.name, Account: oidcID(id.issuer, id.subject), Remote: clientIP(r), Detail: "单点登录：账号已停用"})
		}
		s.oidcFailed(w, r, code, err)
		return
	}
	if saved != nil {
		s.log.Error("cannot save the login", "err", saved)
	}
	sess := s.newSession(u)
	s.auth.endOutdated(sess)
	s.startSession(w, r, sess)
	http.Redirect(w, r, localPath(st.Next), http.StatusFound)
}

// oidcFailed returns to the login page, which knows the text for each code.
func (s *Server) oidcFailed(w http.ResponseWriter, r *http.Request, code string, err error) {
	s.log.Warn("OIDC login failed", "remote", clientIP(r), "err", err)
	http.Redirect(w, r, consolePath+"?"+url.Values{"login_error": {code}}.Encode(), http.StatusFound)
}

type identity struct {
	issuer        string
	subject, name string
	roles         []string
}

func (o *oidcLogin) identify(ctx context.Context, code string, st oidcState) (id identity, err error) {
	p, oc, err := o.discover()
	if err != nil {
		return id, err
	}
	tok, err := oc.Exchange(ctx, code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		return id, err
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok {
		return id, errors.New("the provider returned no id_token")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return id, err
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(st.Nonce)) != 1 {
		return id, errors.New("nonce does not match")
	}
	if idt.Subject == "" { // all of them would be the same user
		return id, errors.New("the id_token has no subject")
	}
	claims := map[string]any{}
	if err := idt.Claims(&claims); err != nil {
		return id, err
	}
	// Many providers put only the subject into the token and the rest here.
	if p.UserInfoEndpoint() != "" {
		info, err := p.UserInfo(ctx, oauth2.StaticTokenSource(tok))
		if err != nil {
			return id, fmt.Errorf("userinfo: %w", err)
		}
		if info.Subject != idt.Subject {
			return id, errors.New("userinfo belongs to another subject")
		}
		more := map[string]any{}
		if err := info.Claims(&more); err != nil {
			return id, err
		}
		for k, v := range more {
			if _, ok := claims[k]; !ok {
				claims[k] = v
			}
		}
	}
	str := func(k string) string { v, _ := claims[k].(string); return v }
	id.issuer, id.subject, id.name = o.cfg.Issuer, idt.Subject, idt.Subject
	for _, k := range []string{"preferred_username", "name", "email"} {
		if v := str(k); v != "" {
			id.name = string([]rune(v)[:min(len([]rune(v)), 200)])
			break
		}
	}
	switch v := claims[o.cfg.RolesClaim].(type) {
	case string:
		id.roles = []string{v}
	case []any:
		for _, x := range v {
			if r, ok := x.(string); ok {
				id.roles = append(id.roles, r)
			}
		}
	}
	return id, nil
}

// allowed does not consider roles given in the console, so that taking the role
// away at the provider is enough to keep somebody out.
func (o *oidcLogin) allowed(id identity) bool {
	return o.cfg.AllowAll || o.isAdmin(id) || len(o.mapped(id)) > 0
}

// mapped are the roles of this cluster that the user's roles at the provider
// stand for. It leaves out admin, see isAdmin.
func (o *oidcLogin) mapped(id identity) (out []string) {
	for _, r := range id.roles {
		if to := o.cfg.RoleMapping[r]; to != "" && to != adminRole && !slices.Contains(out, to) {
			out = append(out, to)
		}
	}
	slices.Sort(out)
	return out
}

func (o *oidcLogin) isAdmin(id identity) bool {
	return slices.ContainsFunc(id.roles, func(r string) bool { return o.cfg.RoleMapping[r] == adminRole })
}
