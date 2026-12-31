package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/itmisx/hopgate/internal/cluster"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// ticketPath is where a subdomain takes over the login from the console.
const ticketPath = consolePath + "auth"

// newTransport speaks HTTP/1.1 over tunnel connections. Request hosts are from
// poolHost, so idle connections are pooled per service and user.
func (s *Server) newTransport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			label, _, _ := strings.Cut(hostname(addr), ".")
			svc, cluster, _ := strings.Cut(label, "--")
			return s.cluster.Dial(ctx, cluster, svc)
		},
		DisableCompression:  true, // pass bodies through untouched
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
}

// poolHost names a service for s.transport. Users never share a connection: the
// owning cluster logs who opened it, and some servers log in a connection rather
// than each request (NTLM).
func poolHost(clusterName, name string, sess *session, by cluster.Actor) string {
	sum := sha256.Sum256([]byte(sess.account + "\x00" + by.Address))
	return hostLabel(clusterName, name) + "." + hex.EncodeToString(sum[:16])
}

// serveSubdomain handles hosts that belong to a single service.
func (s *Server) serveSubdomain(w http.ResponseWriter, r *http.Request, cluster, name string) {
	switch {
	case r.URL.Path == ticketPath:
		s.redeemTicket(w, r)
		return
	case r.URL.Path == consolePath:
		http.Redirect(w, r, s.public.String()+consolePath, http.StatusFound)
		return
	case strings.HasPrefix(r.URL.Path, consolePath):
		http.NotFound(w, r)
		return
	}
	sess := s.auth.granted(s.cookie(r, grantCookie), strings.ToLower(r.Host))
	if sess == nil {
		if !isNavigation(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		u := *s.public
		u.Path = consolePath + "open/" + cluster + "/" + name
		u.RawQuery = url.Values{"next": {r.URL.RequestURI()}}.Encode()
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u.String(), http.StatusFound)
		return
	}
	if isForeign(r) {
		showError(w, r, http.StatusForbidden, errForeign)
		return
	}
	s.proxy(w, r, sess, cluster, name, nil)
}

const errForeign = "该请求由其他服务或网站的页面发起，已拒绝"

// isForeign tells whether a page of another origin has sent the request. To
// browsers, all subdomains are the same site, so they send our cookies along
// with requests that one service makes to another. Only links are left alone.
func isForeign(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		// Browsers leave it out on plain HTTP, and some for WebSockets. Forms of a
		// page with "Referrer-Policy: no-referrer" have the origin null.
		o := r.Header.Get("Origin")
		if o == "" || o == "null" && r.Header.Get("Upgrade") == "" {
			return false
		}
		u, err := url.Parse(o)
		return err != nil || !strings.EqualFold(u.Host, r.Host)
	}
	return !isNavigation(r)
}

// proxy passes a request on to a web service. sh is nil if that has its own
// subdomain.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, sess *session, clusterName, name string, sh *shared) {
	svc := s.cluster.Service(clusterName, name)
	if svc == nil || svc.Type != pb.ServiceType_SERVICE_TYPE_WEB {
		errorPage(w, r, "集群 %s 未接入本集群，或不存在名为 %s 的 Web 服务", clusterName, name)
		return
	}

	if !sess.mayUse(svc) {
		s.refuse(w, r, sess, clusterName, name)
		return
	}
	if isNavigation(r) || r.Method != http.MethodGet && r.Method != http.MethodHead {
		sess.touch()
	}

	// Logging out also ends long-lived requests such as WebSockets.
	by := cluster.Actor{User: sess.user, Address: clientIP(r)}
	ctx, cancel := context.WithCancel(cluster.WithActor(r.Context(), by))
	defer cancel()
	defer context.AfterFunc(sess.ctx, cancel)()

	p := &httputil.ReverseProxy{
		Transport:     s.transport,
		FlushInterval: -1, // deliver streamed responses (SSE, logs) immediately
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", poolHost(clusterName, name, sess, by)
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Proto", s.public.Scheme)
			if sh != nil {
				keepCookies(pr.Out.Header, sh.label)
			}
			dropOwnCookies(pr.Out.Header)
			if svc.HostHeader == "" {
				// Keeping the public host makes redirects, absolute links and
				// Origin checks of the upstream come out right by themselves.
				pr.Out.Host = pr.In.Host
				return
			}
			pr.Out.Host = svc.HostHeader
			// Upstreams compare these with Host to reject cross-site requests
			// and WebSockets, so they have to change together.
			for _, h := range []string{"Origin", "Referer"} {
				if u, err := url.Parse(pr.Out.Header.Get(h)); err == nil && strings.EqualFold(u.Host, pr.In.Host) {
					u.Scheme, u.Host = targetScheme(svc), svc.HostHeader
					pr.Out.Header.Set(h, u.String())
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			s.noteWeb(r, sess, clusterName, name, resp.StatusCode)
			s.fixResponse(resp.Header, clusterName, svc, r.Host)
			if c := resp.StatusCode; c == http.StatusMovedPermanently || c == http.StatusPermanentRedirect {
				// Browsers keep these for good, even after the service got
				// another target.
				resp.Header.Set("Cache-Control", "no-store")
			}
			if sh != nil {
				return s.fixShared(resp, r, sh)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.noteWeb(r, sess, clusterName, name, 0)
			if r.Context().Err() == nil {
				s.log.Warn("proxy error", "cluster", clusterName, "service", name, "err", err)
			}
			errorPage(w, r, "无法访问 %s：%v", name, err)
		},
	}
	p.ServeHTTP(w, r.WithContext(ctx))
}

// redeemTicket logs the user in on a subdomain.
func (s *Server) redeemTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q, host := r.URL.Query(), strings.ToLower(r.Host)
	if id, ok := s.auth.redeem(q.Get("ticket"), host); ok {
		s.setCookie(w, grantCookie, id, int(sessionMax.Seconds()))
	} else if s.auth.granted(s.cookie(r, grantCookie), host) == nil {
		// Not redirecting to next: without cookies that would loop forever.
		errorPage(w, r, "访问凭证已失效，请返回控制台重新打开")
		return
	}
	http.Redirect(w, r, localPath(q.Get("next")), http.StatusTemporaryRedirect)
}

// isNavigation tells page loads, which may be redirected to the login, from
// API calls and WebSockets, which need a plain error.
func isNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.Header.Get("Upgrade") != "" {
		return false
	}
	if m := r.Header.Get("Sec-Fetch-Mode"); m != "" {
		return m == "navigate"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// isOwnCookie recognizes cookies set by this program.
func isOwnCookie(pair string) bool {
	name, _, _ := strings.Cut(pair, "=")
	name = strings.TrimPrefix(strings.TrimSpace(name), "__Host-")
	for _, own := range []string{sessionCookie, grantCookie, targetCookie, oidcCookie, langCookie} {
		// With any port: those of other clusters on this host are secret too.
		if name == own || strings.HasPrefix(name, own+"_") {
			return true
		}
	}
	return false
}

// dropOwnCookies keeps our credentials away from the upstream while leaving
// all other cookies byte for byte as they were.
func dropOwnCookies(h http.Header) {
	var keep []string
	for _, line := range h.Values("Cookie") {
		for _, pair := range strings.Split(line, ";") {
			if pair = strings.TrimSpace(pair); pair != "" && !isOwnCookie(pair) {
				keep = append(keep, pair)
			}
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

// fixResponse translates headers that refer to intranet addresses.
func (s *Server) fixResponse(h http.Header, cluster string, svc *pb.Service, publicHost string) {
	for _, name := range []string{"Location", "Content-Location"} {
		if v := h.Get(name); v != "" {
			h.Set(name, s.fixLocation(v, cluster, svc, publicHost))
		}
	}
	cookies := h.Values("Set-Cookie")
	h.Del("Set-Cookie")
	for _, c := range cookies {
		if !isOwnCookie(c) {
			h.Add("Set-Cookie", s.fixSetCookie(c))
		}
	}
}

// fixLocation maps absolute redirects to the matching public address. That
// covers the service itself as well as other web services of the same cluster,
// e.g. an app redirecting to a separate single sign-on service.
func (s *Server) fixLocation(loc, cluster string, svc *pb.Service, publicHost string) string {
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" {
		return loc // relative ones already work
	}
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return loc
	}
	to := func(name string) string {
		if s.subs {
			pub := s.serviceURL(cluster, name)
			u.Scheme, u.Host = pub.Scheme, pub.Host
			return u.String()
		}
		if name == svc.Name {
			u.Scheme, u.Host = s.public.Scheme, publicHost
			return u.String()
		}
		next := &url.URL{Path: "/" + strings.TrimPrefix(u.Path, "/"), RawPath: u.RawPath, RawQuery: u.RawQuery}
		sel := &url.URL{
			Scheme: s.public.Scheme, Host: publicHost, Fragment: u.Fragment,
			Path: consolePath + "open/" + cluster + "/" + name, RawQuery: url.Values{"next": {next.String()}}.Encode(),
		}
		return sel.String()
	}
	// The upstream used our host but doesn't know the public scheme or port.
	if strings.EqualFold(u.Hostname(), hostname(publicHost)) {
		return to(svc.Name)
	}
	if pointsTo(u, svc) {
		return to(svc.Name)
	}
	for _, other := range s.cluster.Services(cluster) {
		if other.Type == pb.ServiceType_SERVICE_TYPE_WEB && pointsTo(u, other) {
			return to(other.Name)
		}
	}
	return loc
}

func pointsTo(u *url.URL, svc *pb.Service) bool {
	target, err := url.Parse(svc.Target)
	if err != nil {
		return false
	}
	scheme := u.Scheme
	if scheme == "" { // "//host/path"
		scheme = target.Scheme
	}
	if strings.EqualFold(u.Hostname(), target.Hostname()) && port(u.Port(), scheme) == port(target.Port(), target.Scheme) {
		return true
	}
	if svc.HostHeader == "" {
		return false
	}
	hh := &url.URL{Host: svc.HostHeader}
	return strings.EqualFold(u.Hostname(), hh.Hostname()) && (hh.Port() == "" || hh.Port() == port(u.Port(), scheme))
}

func port(p, scheme string) string {
	if p != "" {
		return p
	}
	if scheme == "https" {
		return "443"
	}
	return "80"
}

func targetScheme(svc *pb.Service) string {
	if strings.HasPrefix(svc.Target, "https:") {
		return "https"
	}
	return "http"
}

// fixSetCookie drops attributes a browser would reject the cookie for:
// Domain names the intranet host, and Secure is impossible on plain HTTP.
func (s *Server) fixSetCookie(c string) string {
	parts := strings.Split(c, ";")
	out := parts[:1]
	for _, p := range parts[1:] {
		k, v, _ := strings.Cut(strings.ToLower(p), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "domain" {
			continue
		}
		if s.public.Scheme == "http" && (k == "secure" || k == "samesite" && v == "none") {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, ";")
}

func (s *Server) refuse(w http.ResponseWriter, r *http.Request, sess *session, cluster, name string) {
	s.noteDenied(r, sess, cluster, name)
	showError(w, r, http.StatusForbidden, "当前账号无权使用 %s，请联系管理员", name)
}

func errorPage(w http.ResponseWriter, r *http.Request, msg string, args ...any) {
	showError(w, r, http.StatusBadGateway, msg, args...)
}

// english has the texts of the pages below. All others are translated by the
// console, see i18n.ts.
var english = map[string]string{
	"无法访问":  "Not available",
	"返回控制台": "Back to the console",
	"集群 %s 未接入本集群，或不存在名为 %s 的 Web 服务": "Cluster %s is not connected to this cluster, or has no web service named %s",
	"无法访问 %s：%v": "Cannot access %s: %v",
	"访问凭证已失效，请返回控制台重新打开": "Access has expired. Open the service from the console again.",
	errForeign: "The request was sent by a page of another service or site and has been refused",
	"当前账号无权使用 %s，请联系管理员": "This account is not allowed to use %s. Contact an administrator.",
	// In terminals.
	"[已拦截] 当前账号缺少权限：%s": "[Blocked] Missing permission: %s",
	"终端：执行修改类命令":        "Terminal: run changing commands",
	"终端：执行删除类命令":        "Terminal: run deleting commands",
}

// translator returns the texts in the language chosen in the console, or else
// in the one the browser prefers.
func translator(r *http.Request) func(string) string {
	var lang string
	if c, err := r.Cookie(langCookie); err == nil {
		lang = c.Value
	} else {
		lang = r.Header.Get("Accept-Language")
	}
	return func(text string) string {
		if lang == "" || strings.HasPrefix(strings.ToLower(lang), "zh") {
			return text
		}
		return english[text]
	}
}

func showError(w http.ResponseWriter, r *http.Request, status int, msg string, args ...any) {
	t := translator(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><title>` + t("无法访问") + `</title>` +
		`<body style="font:16px/1.6 system-ui;max-width:40rem;margin:15vh auto;padding:0 1rem"><h1 style="font-size:1.4rem">` + t("无法访问") + `</h1><p>` +
		html.EscapeString(fmt.Sprintf(t(msg), args...)) + `</p><p><a href="` + consolePath + `">` + t("返回控制台") + `</a></p>`))
}
