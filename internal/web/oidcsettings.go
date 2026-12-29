package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
)

// oidcSettings are those from the console, kept in the database.
// The config file takes precedence.
type oidcSettings struct {
	Enabled bool `json:"enabled"`
	config.OIDC
}

func (s *Server) oidcIssuer() string {
	if o := s.oidc.Load(); o != nil {
		return o.cfg.Issuer
	}
	return ""
}

func (s *Server) newOIDC(cfg *config.OIDC) *oidcLogin {
	return &oidcLogin{cfg: cfg, redirect: s.public.String() + consolePath + "api/oidc/callback", client: s.oidcClient}
}

func (s *Server) openOIDC(cfg *config.Config) error {
	s.oidcClient = &http.Client{Timeout: 10 * time.Second}
	if cfg.HTTP.OIDC != nil {
		s.oidcFixed = true
		s.oidc.Store(s.newOIDC(cfg.HTTP.OIDC))
		return nil
	}
	set, err := s.readOIDC()
	if err != nil {
		return err
	}
	if set.Enabled {
		if err := set.OIDC.Validate(); err != nil {
			// Local administrators can still log in and correct it.
			s.log.Error("single sign-on is off, check its settings in the console", "err", err)
			return nil
		}
		s.oidc.Store(s.newOIDC(&set.OIDC))
	}
	return nil
}

func (s *Server) readOIDC() (*oidcSettings, error) {
	set := &oidcSettings{}
	b, err := s.db.Get(store.OIDC)
	if b == nil && err == nil {
		return set, nil
	}
	var old struct { // from before there was a mapping
		AllowedRoles []string `json:"allowed_roles"`
	}
	if err == nil {
		err = errors.Join(json.Unmarshal(b, set), json.Unmarshal(b, &old))
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", store.OIDC, err)
	}
	for _, r := range old.AllowedRoles {
		if set.RoleMapping == nil {
			set.RoleMapping = map[string]string{}
		}
		if set.RoleMapping[r] == "" {
			set.RoleMapping[r] = defaultRole
		}
	}
	return set, nil
}

// mapping is one entry of config.OIDC.RoleMapping.
type mapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func parseMapping(in []mapping) (map[string]string, error) {
	out := map[string]string{}
	for _, m := range in {
		from, to := strings.TrimSpace(m.From), strings.TrimSpace(m.To)
		switch {
		case from == "" && to == "":
			continue
		case from == "" || to == "":
			return nil, errors.New("请完整填写角色映射")
		case out[from] != "":
			return nil, fmt.Errorf("角色映射中的 %q 重复", from)
		}
		out[from] = to
	}
	return out, nil
}

func listMapping(m map[string]string) []mapping {
	out := []mapping{}
	for _, from := range slices.Sorted(maps.Keys(m)) {
		out = append(out, mapping{from, m[from]})
	}
	return out
}

// checkMapping makes sure that all roles exist that others are mapped to.
func (st *userState) checkMapping(m map[string]string) error {
	for _, x := range listMapping(m) {
		if x.To != adminRole && !st.hasRole(x.To) {
			return fmt.Errorf("角色 %q 不存在，可能已被删除", x.To)
		}
	}
	return nil
}

type oidcForm struct {
	Enabled      bool      `json:"enabled"`
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"clientId"`
	ClientSecret string    `json:"clientSecret,omitempty"` // never sent to the browser
	Label        string    `json:"label"`
	Scopes       []string  `json:"scopes"`
	RolesClaim   string    `json:"rolesClaim"`
	AllowAll     bool      `json:"allowAll"`
	RoleMapping  []mapping `json:"roleMapping"`

	// Of the administrator, to confirm the change:
	Password string `json:"password,omitempty"`
	Code     string `json:"code,omitempty"`
}

func (s *Server) handleOIDCSettings(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, adminOnly) == nil {
		return
	}
	set := &oidcSettings{}
	if s.oidcFixed {
		set.Enabled, set.OIDC = true, *s.oidc.Load().cfg
	} else {
		var err error
		if set, err = s.readOIDC(); err != nil {
			s.internalError(w, err)
			return
		}
	}
	list := func(l []string) []string { return append([]string{}, l...) }
	scopes := set.Scopes
	if scopes == nil {
		scopes = []string{"profile", "email"}
	}
	entry := s.public.String() + consolePath + "api/oidc/"
	writeJSON(w, http.StatusOK, struct {
		oidcForm
		HasSecret bool   `json:"hasSecret"`
		Fixed     bool   `json:"fixed"`
		Callback  string `json:"callback"`
		Entry     string `json:"entry"`
	}{oidcForm{
		Enabled: set.Enabled && s.oidc.Load() != nil, Issuer: set.Issuer, ClientID: set.ClientID, Label: set.Label, Scopes: list(scopes), RolesClaim: set.RolesClaim,
		AllowAll: set.AllowAll, RoleMapping: listMapping(set.RoleMapping),
	}, set.ClientSecret != "", s.oidcFixed, entry + "callback", entry + "login"})
}

func (s *Server) oidcRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/oidc", s.handleOIDCSettings)
	mux.HandleFunc("PUT /api/oidc", manage(s, adminOnly, auditOIDC, s.saveOIDC))
	mux.HandleFunc("POST /api/oidc/test", manage(s, adminOnly, "", func(_ *http.Request, in oidcForm, _ *auditEvent) (any, error) {
		if err := checkIssuer(in.Issuer); err != nil {
			return nil, err
		}
		return nil, s.tryOIDC(s.newOIDC(&config.OIDC{Issuer: strings.TrimSpace(in.Issuer)}))
	}))
}

func checkIssuer(issuer string) error {
	o := config.OIDC{Issuer: strings.TrimSpace(issuer), ClientID: "x", AllowAll: true}
	if u, err := url.Parse(o.Issuer); o.Validate() != nil || err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(o.Issuer, " \t\r\n") {
		return errors.New("签发者地址须以 https:// 开头，例如 https://sso.example.com（仅本机地址可使用 http）")
	}
	return nil
}

func (s *Server) tryOIDC(o *oidcLogin) error {
	if _, _, err := o.discover(); err != nil {
		msg := []rune(err.Error()) // may contain a whole page
		if len(msg) > 300 {
			msg = append(msg[:300], '…')
		}
		return errors.New("无法获取身份提供商的配置，请检查签发者地址：" + string(msg))
	}
	return nil
}

// saveOIDC changes who can log in as whom. A stolen login must not be enough
// for that, as it would open a door that stays: so it takes the password, which
// only local administrators have.
func (s *Server) saveOIDC(r *http.Request, in oidcForm, e *auditEvent) (any, error) {
	sess := s.session(r)
	switch {
	case s.oidcFixed:
		return nil, errors.New("单点登录由配置文件管理，请修改配置文件并重启服务")
	case sess == nil:
		return nil, errors.New("登录已过期")
	case sess.method != methodPassword:
		return nil, errors.New("请使用本地管理员账号登录后修改")
	}
	clean := func(l []string) (out []string) {
		for _, v := range l {
			if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	old, err := s.readOIDC()
	if err != nil {
		return nil, err
	}
	roles, err := parseMapping(in.RoleMapping)
	if err != nil {
		return nil, err
	}
	st, err := s.users.read()
	if err != nil {
		return nil, err
	}
	if err := st.checkMapping(roles); err != nil {
		return nil, err
	}
	set := &oidcSettings{Enabled: in.Enabled, OIDC: config.OIDC{
		Issuer: strings.TrimSpace(in.Issuer), ClientID: strings.TrimSpace(in.ClientID), ClientSecret: in.ClientSecret,
		Label: strings.TrimSpace(in.Label), Scopes: append([]string{}, clean(in.Scopes)...), RolesClaim: strings.TrimSpace(in.RolesClaim),
		AllowAll: in.AllowAll, RoleMapping: roles,
	}}
	secret := "，已更换密钥"
	if set.ClientSecret == "" {
		secret = ""
		// Never send the secret to another address than the one it was meant for.
		if set.Issuer == old.Issuer && set.ClientID == old.ClientID {
			set.ClientSecret = old.ClientSecret
		}
	}
	next := s.newOIDC(&set.OIDC)
	if set.Enabled {
		if err := checkIssuer(set.Issuer); err != nil {
			return nil, err
		}
		switch {
		case set.ClientID == "":
			return nil, errors.New("请填写 Client ID")
		case set.ClientSecret == "" && old.ClientSecret != "":
			return nil, errors.New("变更签发者地址或 Client ID 后，须重新填写密钥")
		case set.ClientSecret == "":
			return nil, errors.New("请填写密钥")
		case !set.AllowAll && len(set.RoleMapping) == 0:
			return nil, errors.New("请添加角色映射，或允许未匹配的用户登录")
		}
		if err := set.OIDC.Validate(); err != nil {
			return nil, err
		}
		if err := s.tryOIDC(next); err != nil {
			return nil, err
		}
	}
	e.Detail = set.describe() + secret

	if err := s.confirm(r, sess, in.Password, in.Code, *e); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return nil, err
	}

	s.logins.Lock()
	defer s.logins.Unlock()
	if s.session(r) != sess { // another administrator may have ended it by now
		return nil, errors.New("登录已过期")
	}
	// What users may do because of the settings shows at the next login.
	if err := s.users.change(func(st *userState) error {
		if err := st.checkMapping(roles); err != nil { // one may have been removed by now
			return err
		}
		for _, u := range st.Users {
			u.MappedRoles, u.OIDCAdmin = nil, false
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := s.db.Put(store.OIDC, b); err != nil {
		return nil, err
	}
	if !set.Enabled {
		next = nil
	}
	s.oidc.Store(next)
	s.auth.endOIDC()
	return nil, nil
}

func listed(l []string) string {
	if len(l) == 0 {
		return "无"
	}
	return strings.Join(l, "、")
}

func (set *oidcSettings) describe() string {
	state, others := "停用", "拒绝登录"
	if set.Enabled {
		state = "启用"
	}
	if set.AllowAll {
		others = "以 viewer 角色登录"
	}
	var mapped []string
	for _, m := range listMapping(set.RoleMapping) {
		mapped = append(mapped, m.From+" → "+m.To)
	}
	return fmt.Sprintf("%s，签发者 %s，Client ID %s，角色映射：%s，未匹配的用户：%s", state, set.Issuer, set.ClientID,
		listed(mapped), others)
}
