// Package web serves the browser UI: login, service list, web proxy and SSH
// terminal.
package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/store"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// dist is built from frontend/ by "make frontend".
//
//go:embed all:dist
var distFS embed.FS

type Server struct {
	cluster    *cluster.Cluster
	log        *slog.Logger
	auth       *auth
	hostKeys   *hostkeys.Store
	users      *users
	oidc       atomic.Pointer[oidcLogin] // nil if not in use
	oidcFixed  bool                      // set in the config file, not in the console
	db         *store.Store
	oidcClient *http.Client
	recordings *recordings
	audit      *auditLog
	proxies    []netip.Prefix // trusted ones in front of us
	files      files
	// logins is held by logins, and by changes of users until sessions that no
	// longer fit have ended, so that none starts in between.
	logins     sync.RWMutex
	listen     *config.Listener // where other clusters connect, may be nil
	public     *url.URL         // origin of the UI
	subs       bool             // every web service has its own subdomain of public
	console    http.Handler
	transport  *http.Transport
	resumeTime time.Duration // changed in tests
	cfg        *config.Config
	// Restart is called when everything has to be read again.
	Restart func()
}

func New(cfg *config.Config, db *store.Store, c *cluster.Cluster, log *slog.Logger) (*Server, error) {
	public, err := config.ParseOrigin(cfg.HTTP.PublicURL)
	if err != nil {
		return nil, err
	}
	hk, err := hostkeys.Load(db, store.HostKeys)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, cluster: c, db: db, log: log, hostKeys: hk,
		auth: newAuth(), resumeTime: resumeTime,
		listen: cfg.Listen, public: public, subs: cfg.HTTP.Subdomains, proxies: cfg.HTTP.Proxies(),
	}
	s.transport = s.newTransport()
	if s.users, err = openUsers(db, !cfg.HTTP.DisablePasswordLogin, s.oidcIssuer); err != nil {
		return nil, err
	}
	if s.users.initial != "" {
		log.Warn("log in with this initial password and change it; it is shown only once", "username", DefaultUsername, "password", s.users.initial)
		s.users.initial = ""
	}
	if err := s.openOIDC(cfg); err != nil {
		return nil, err
	}
	if o := s.oidc.Load(); o != nil {
		st, err := s.users.read()
		if err == nil {
			err = st.checkMapping(o.cfg.RoleMapping)
		}
		if err != nil { // no reason not to start: the users just lack the permissions
			log.Warn("check the role mapping of single sign-on", "err", err)
		}
	}
	if s.recordings, err = openRecordings(cfg.DataDir, cfg.HTTP.RecordingDays, cfg.HTTP.RecordingGB, log); err != nil {
		return nil, err
	}
	s.auth.keepIn(db, log)
	if err := s.auth.restore(s.restoreSession); err != nil {
		return nil, err
	}
	indexDir := ""
	if cfg.Standby != nil {
		// SQLite had better not share a file over the network. Whoever takes over
		// makes a new one.
		if indexDir, err = os.MkdirTemp("", "hopgate-"); err != nil {
			return nil, err
		}
	}
	if s.audit, err = openAudit(cfg.DataDir, indexDir, cfg.HTTP.RecordingDays, log); err != nil {
		return nil, err
	}
	c.OnManaged(s.noteManaged)

	mux := http.NewServeMux()
	dist, _ := fs.Sub(distFS, "dist")
	files := http.FileServerFS(dist)
	mux.HandleFunc("GET /assets/", func(w http.ResponseWriter, r *http.Request) {
		if _, err := fs.Stat(dist, strings.TrimPrefix(r.URL.Path, "/")); err == nil {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // names contain a hash
		}
		files.ServeHTTP(w, r)
	})
	mux.Handle("GET /favicon.svg", files)
	mux.HandleFunc("GET /page.js", s.handlePageScript)
	mux.HandleFunc("/", s.handlePage)                                                                        // every other path is a page of the single-page app
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) }) // for probes
	mux.HandleFunc("GET /api/", http.NotFound)
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("GET /api/login", s.handleLoginOptions)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/oidc/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /api/oidc/callback", s.handleOIDCCallback)
	s.oidcRoutes(mux)
	if s.users.password {
		mux.HandleFunc("POST /api/account/password", s.accountHandler(auditPassword, s.changePassword))
		mux.HandleFunc("POST /api/account/password/skip", s.handleSkipChange)
		mux.HandleFunc("POST /api/account/totp/setup", s.handleTOTPSetup)
		mux.HandleFunc("POST /api/account/totp/enable", s.accountHandler(auditTOTPOn, s.enableTOTP))
		mux.HandleFunc("POST /api/account/totp/disable", s.accountHandler(auditTOTPOff, s.disableTOTP))
	}
	mux.HandleFunc("GET /api/recordings", s.handleRecordings)
	mux.HandleFunc("GET /api/recordings/{id}", s.handleRecording)
	mux.HandleFunc("GET /api/recordings/{id}/info", s.handleRecordingInfo)
	mux.HandleFunc("GET /api/audit", s.handleAudit)
	mux.HandleFunc("GET /api/audit/users", s.handleAuditUsers)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("POST /api/session/renew", s.handleRenew)
	mux.HandleFunc("GET /api/clusters", s.handleClusters)
	s.manageRoutes(mux)
	s.userRoutes(mux)
	mux.HandleFunc("POST /api/export", manage(s, adminOnly, auditExport, s.export))
	mux.HandleFunc("POST /api/import", s.handleImport)
	mux.HandleFunc("GET /api/terminal", s.handleTerminal)
	mux.HandleFunc("POST /api/terminals/{id}/transfers", s.handlePrepareTransfer)
	mux.HandleFunc("POST /api/terminals/{id}/files/{action}", s.handleFiles)
	for _, method := range []string{"GET", "PUT", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /api/kube/{id}/{path...}", s.handleKube)
	}
	mux.HandleFunc("PUT /api/transfers/{ticket}", s.handleUpload)
	mux.HandleFunc("GET /api/transfers/{ticket}", s.handleDownload)
	mux.HandleFunc("/open/{cluster}/{service}", s.handleOpen)
	s.console = http.StripPrefix(strings.TrimSuffix(consolePath, "/"), mux)
	return s, nil
}

// Run removes what is kept no longer until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	tick, often := time.NewTicker(time.Hour), time.NewTicker(10*time.Second)
	defer tick.Stop()
	defer often.Stop()
	for {
		s.recordings.cleanUp()
		s.audit.cleanUp()
		for hour := false; !hour; {
			select {
			case <-ctx.Done():
				return nil
			case <-often.C:
				s.endReplaced()
			case <-tick.C:
				hour = true
			}
		}
	}
}

// consolePath is where the console lives. Everything else on the same address
// belongs to the web services, see serveShared.
const consolePath = "/@hopgate/"

// HealthPath answers as long as the program works.
const HealthPath = consolePath + "healthz"

// ServeHTTP separates the console from proxied web services.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = s.findClient(r)
	host := strings.ToLower(r.Host)
	if h, p, err := net.SplitHostPort(host); err == nil && p == port("", s.public.Scheme) {
		host = h // default port written out
	}
	if label, ok := strings.CutSuffix(host, "."+s.public.Host); ok && s.subs {
		if clusterName, svc, ok := parseLabel(label); ok {
			s.serveSubdomain(w, r, clusterName, svc)
			return
		}
	}
	switch {
	case !s.knownHost(host):
		http.Error(w, "unknown host; open "+s.public.String(), http.StatusMisdirectedRequest)
	case strings.HasPrefix(r.URL.Path, consolePath):
		s.serveConsole(w, r)
	case r.URL.Path+"/" == consolePath:
		http.Redirect(w, r, consolePath, http.StatusFound)
	case !s.subs:
		s.serveShared(w, r)
	case isNavigation(r):
		http.Redirect(w, r, consolePath, http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

// knownHost accepts the public host and, for direct access, IP addresses and
// localhost. Other names are refused because somebody else's DNS may point
// them here to get around the browser's same-origin policy.
func (s *Server) knownHost(host string) bool {
	h := strings.Trim(hostname(host), "[]")
	return host == s.public.Host || h == "localhost" || net.ParseIP(h) != nil
}

func (s *Server) serveConsole(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
		"connect-src 'self' "+s.wsOrigin(r)+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	// Pages of web services, which may share our origin, get no hold of a
	// console window they open.
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	s.console.ServeHTTP(w, r)
}

// handlePage serves the single-page app together with the token its requests
// need. Scripts of a web service on the same origin must not see the token, so
// it is only given to a page the browser itself is about to show: the
// Sec-Fetch headers cannot be set by scripts, and framing is not allowed.
// Browsers send them on HTTPS and localhost only.
func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if d := r.Header.Get("Sec-Fetch-Dest"); d != "" && d != "document" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	page, err := distFS.ReadFile("dist/index.html")
	if err != nil {
		http.Error(w, "the UI is missing from this build; run: make build", http.StatusServiceUnavailable)
		return
	}
	if sess := s.cookieSession(r); sess != nil {
		page = bytes.Replace(page, []byte("<head>"), []byte(`<head><meta name="token" content="`+sess.token+`">`), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}

func hostname(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// hostLabel is the name of a web service in host names and cookies.
func hostLabel(cluster, service string) string { return service + "--" + cluster }

func parseLabel(label string) (cluster, service string, ok bool) {
	service, cluster, ok = strings.Cut(label, "--")
	return cluster, service, ok && config.ValidName(service) && config.ValidName(cluster)
}

// serviceURL is the origin of a web service with its own subdomain.
func (s *Server) serviceURL(cluster, service string) *url.URL {
	return &url.URL{Scheme: s.public.Scheme, Host: hostLabel(cluster, service) + "." + s.public.Host}
}

func (s *Server) wsOrigin(r *http.Request) string {
	return "ws" + strings.TrimPrefix(s.public.Scheme, "http") + "://" + r.Host
}

// sameOrigin guards against requests forged by other sites, including
// subdomains, which SameSite cookies treat as the same site.
func (s *Server) sameOrigin(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// Cookie names. The __Host- prefix keeps subdomains from overwriting them.
// Browsers share cookies between ports, so several clusters on one host need
// the port to tell theirs apart.
func (s *Server) cookieName(name string) string {
	if p := s.public.Port(); p != "" {
		name += "_" + p
	}
	if s.public.Scheme == "https" {
		return "__Host-" + name
	}
	return name
}

const (
	sessionCookie = "hopgate_session"
	grantCookie   = "hopgate_grant"
	// targetCookie names the web service opened last, see serveShared.
	targetCookie = "hopgate_target"
	// langCookie is set by the console. It has no port, and is not a secret.
	langCookie = "hopgate_lang"
)

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(name), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.public.Scheme == "https",
	})
}

func (s *Server) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(s.cookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}

// cookieSession identifies the user by cookie alone. That is enough to use a
// web service, but not for the console's API: see anySession.
func (s *Server) cookieSession(r *http.Request) *session {
	return s.auth.session(s.cookie(r, sessionCookie))
}

const (
	tokenHeader = "X-HopGate-Token"
	// Browsers cannot add headers to WebSockets, so there the token follows
	// this name in the list of subprotocols.
	terminalProtocol = "hopgate"
)

// anySession also asks for the token from handlePage, which proves that the
// request comes from the console and not from a web service's page. It includes
// sessions that still have to answer whether to replace an initial password.
func (s *Server) anySession(r *http.Request) *session {
	token := r.Header.Get(tokenHeader)
	if v, ok := strings.CutPrefix(r.Header.Get("Sec-WebSocket-Protocol"), terminalProtocol+","); ok {
		token = strings.TrimSpace(v)
	}
	sess := s.cookieSession(r)
	if sess == nil || subtle.ConstantTimeCompare([]byte(token), []byte(sess.token)) != 1 {
		return nil
	}
	return sess
}

// session is for requests that need a login. Any but GET, which pages also send
// by themselves, shows that the user is active.
func (s *Server) session(r *http.Request) *session {
	sess := s.ready(s.anySession(r))
	if sess != nil && r.Method != http.MethodGet {
		sess.touch()
	}
	return sess
}

func (s *Server) ready(sess *session) *session {
	if sess != nil && !s.auth.askChange(sess) {
		return sess
	}
	return nil
}

type clusterJSON struct {
	Name     string        `json:"name"`
	Self     bool          `json:"self"`
	Online   bool          `json:"online"`
	Version  string        `json:"version,omitempty"`
	Services []serviceJSON `json:"services"`
	Links    []linkJSON    `json:"links"`
}

type linkJSON struct {
	Direction string     `json:"direction"` // in: it connects to us, out: we connect to it
	Managed   bool       `json:"managed"`   // can be changed in the console
	Enabled   bool       `json:"enabled"`
	Online    bool       `json:"online"`
	Since     *time.Time `json:"since,omitempty"`
	Address   string     `json:"address,omitempty"`
	Error     string     `json:"error,omitempty"`
	// AllowManage: the cluster that accepts the link may manage the services of
	// the other.
	AllowManage bool `json:"allowManage,omitempty"`
}

type serviceJSON struct {
	Name   string `json:"name"`
	Type   string `json:"type"` // empty if unknown
	Target string `json:"target"`
	// Settings are there if the user may edit the service.
	Settings *cluster.Form `json:"settings,omitempty"`
	// Usable is false if the user can only manage it.
	Usable bool `json:"usable"`
	// Outdated is set if this cluster needs an upgrade, to use the service or to
	// know all of its settings.
	Outdated bool `json:"outdated,omitempty"`
	// AllowedRoles is for those who manage services.
	AllowedRoles []string `json:"allowedRoles,omitempty"`
	// HostKey is set if there is a remembered one that the user may reset.
	HostKey bool `json:"hostKey,omitempty"`
}

func (s *Server) handleClusters(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out := []clusterJSON{}
	for _, c := range s.cluster.Clusters() {
		j := clusterJSON{Name: c.Name, Self: c.Self, Online: c.Online, Version: c.Version, Services: []serviceJSON{}, Links: []linkJSON{}}
		for _, l := range c.Links {
			lj := linkJSON{Direction: "out", Managed: l.Managed, Enabled: !l.Disabled, Online: l.Online, Address: l.Address, Error: l.Error, AllowManage: l.AllowManage}
			if l.Inbound {
				lj.Direction = "in"
			}
			if l.Online {
				lj.Since = &l.Since
			}
			j.Links = append(j.Links, lj)
		}
		for _, svc := range c.Services {
			manages := sess.can(servicesManage)
			if !sess.mayUse(svc) && !manages {
				continue
			}
			sj := serviceJSON{Name: svc.Name, Target: svc.Target, Usable: sess.mayUse(svc)}
			if !cluster.Supported(svc) {
				sj.Usable, sj.Outdated = false, true
			}
			switch svc.Type {
			case pb.ServiceType_SERVICE_TYPE_WEB:
				sj.Type = config.TypeWeb
			case pb.ServiceType_SERVICE_TYPE_SSH:
				sj.Type = config.TypeSSH
			case pb.ServiceType_SERVICE_TYPE_TERMINAL:
				sj.Type = "terminal"
			case pb.ServiceType_SERVICE_TYPE_MYSQL:
				sj.Type = config.TypeMySQL
			case pb.ServiceType_SERVICE_TYPE_POSTGRES:
				sj.Type = config.TypePostgres
			case pb.ServiceType_SERVICE_TYPE_K8S:
				sj.Type = config.TypeK8s
			}
			if manages {
				sj.Settings = s.cluster.Settings(c.Name, svc)
				sj.Outdated = sj.Outdated || !cluster.Editable(svc)
				if sj.Settings != nil && !sess.admin && (sj.Settings.Type == config.TypeShell || !sess.isFor(svc)) {
					sj.Settings = nil
				}
				sj.AllowedRoles = svc.AllowedRoles
			}
			sj.HostKey = manages && sess.isFor(svc) && s.hasHostKey(c.Name, svc)
			j.Services = append(j.Services, sj)
		}
		out = append(out, j)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleOpen shows a web service, continuing at ?next=.
func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	clusterName, svc := r.PathValue("cluster"), r.PathValue("service")
	if !config.ValidName(clusterName) || !config.ValidName(svc) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	sess := s.ready(s.cookieSession(r))
	if sess == nil {
		s.toLogin(w, r, consolePath+strings.TrimPrefix(r.URL.RequestURI(), "/"))
		return
	}
	if found := s.cluster.Service(clusterName, svc); found != nil && !sess.mayUse(found) {
		s.refuse(w, r, sess, clusterName, svc)
		return
	}
	next := localPath(r.URL.Query().Get("next"))
	if s.subs {
		u := s.serviceURL(clusterName, svc)
		u.Path = ticketPath
		u.RawQuery = url.Values{"ticket": {s.auth.newTicket(sess, u.Host)}, "next": {next}}.Encode()
		next = u.String()
	} else {
		label := hostLabel(clusterName, svc)
		s.setCookie(w, targetCookie, label, int(sessionMax.Seconds()))
		path, query, _ := strings.Cut(next, "?")
		if _, query = unmark(query); query != "" {
			path += "?" + query
		}
		next = mark(path, label)
	}
	// 307 keeps the method and body of redirects between services.
	http.Redirect(w, r, next, http.StatusTemporaryRedirect)
}

// toLogin sends page loads to the login, which returns to next.
func (s *Server) toLogin(w http.ResponseWriter, r *http.Request, next string) {
	if !isNavigation(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, consolePath+"?"+url.Values{"next": {next}}.Encode(), http.StatusFound)
}

// localPath makes sure a redirect stays on the current host.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n\t") {
		return "/"
	}
	return p
}
