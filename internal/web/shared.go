package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// Without subdomains, all web services share the address of the console. To
// use several at once, requests name theirs in the query, as in
// /path?_hg=service--cluster: that way pages find their own path unchanged.
//
// Pages know nothing of the parameter. What they load, or link to, is told by
// the Referer header, and gets redirected to an address with the parameter, so
// that it can in turn be told what that loads. For the rest there is page.js.
// Only when all fails, it is the service opened last, except that the bare
// address leads to the console.
//
// This separates services, but does not protect them from each other.

const labelParam = "_hg"

// pageScript is where pages find page.js.
const pageScript = consolePath + "page.js"

//go:embed page.js
var pageJS string

func pageScriptFor(label string) string { return strings.Replace(pageJS, "'LABEL'", "'"+label+"'", 1) }

// pageScriptURL changes with the script, so that browsers can keep it.
func pageScriptURL(label string) string {
	sum := sha256.Sum256([]byte(pageJS))
	return pageScript + "?v=" + hex.EncodeToString(sum[:6]) + "&s=" + label
}

// workerMark follows the label in the address of a worker, as page.js has to be
// included in a different way.
const workerMark = ".w"

// shared is what a request on the shared address is about.
type shared struct {
	label  string
	worker bool // see workerMark
	marked bool // the address itself names the service
}

// unmark returns the query without the label. Everything else stays byte for
// byte as it was.
func unmark(query string) (sh shared, rest string) {
	if !strings.Contains(query, labelParam+"=") {
		return sh, query
	}
	var keep []string
	for _, p := range strings.Split(query, "&") {
		if v, ok := strings.CutPrefix(p, labelParam+"="); ok {
			label, worker := strings.CutSuffix(v, workerMark)
			if _, _, ok := parseLabel(label); ok {
				if !sh.marked {
					sh = shared{label: label, worker: worker, marked: true}
				}
				continue
			}
		}
		keep = append(keep, p)
	}
	return sh, strings.Join(keep, "&")
}

// mark adds the label to an address that has none.
func mark(addr, label string) string {
	addr, fragment, hasFragment := strings.Cut(addr, "#")
	path, query, hasQuery := strings.Cut(addr, "?")
	if sh, _ := unmark(query); !sh.marked {
		if hasQuery && query != "" {
			query += "&"
		}
		addr = path + "?" + query + labelParam + "=" + label
	}
	if hasFragment {
		addr += "#" + fragment
	}
	return addr
}

// trail remembers which service the addresses without a label turned out to
// belong to. Firefox names modules by these when they load others.
type trail struct {
	mu     sync.Mutex
	labels map[string]string
}

const trailMax = 5000

func (t *trail) add(path, label string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.labels == nil || len(t.labels) >= trailMax {
		t.labels = map[string]string{}
	}
	t.labels[path] = label
}

func (t *trail) find(path string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.labels[path]
}

// serveShared sends everything outside the console to the web services.
func (s *Server) serveShared(w http.ResponseWriter, r *http.Request) {
	sess := s.ready(s.cookieSession(r))
	sh, query := unmark(r.URL.RawQuery)
	ref, err := url.Parse(r.Header.Get("Referer"))
	if err != nil || !strings.EqualFold(ref.Host, r.Host) {
		ref = nil
	}
	if ref != nil {
		from, rest := unmark(ref.RawQuery)
		if ref.RawQuery = rest; !sh.marked {
			sh.label = from.label
			if sh.label == "" && sess != nil {
				sh.label = sess.trail.find(ref.Path)
			}
		}
	}
	if sh.label == "" && !isTypedRoot(r) {
		sh.label = s.cookie(r, targetCookie)
	}
	cluster, name, ok := parseLabel(sh.label)
	switch {
	case !ok && isNavigation(r):
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, consolePath, http.StatusFound)
		return
	case !ok:
		http.Error(w, "no service selected", http.StatusNotFound)
		return
	case sess == nil:
		s.toLogin(w, r, mark(r.URL.RequestURI(), sh.label))
		return
	case r.Header.Get("Service-Worker") != "":
		// It could intercept the console and the pages of other services.
		http.Error(w, "service workers are not available on a shared address", http.StatusForbidden)
		return
	case isForeign(r):
		showError(w, r, http.StatusForbidden, errForeign)
		return
	}
	if !sh.marked {
		if loadsMore(r) || isPage(r) {
			sess.trail.add(r.URL.Path, sh.label)
		}
		if loadsMore(r) {
			w.Header().Set("Cache-Control", "no-store")
			// Browsers take what follows // for the name of a host.
			http.Redirect(w, r, mark("/"+strings.TrimLeft(r.URL.RequestURI(), "/"), sh.label), http.StatusTemporaryRedirect)
			return
		}
	}

	r = r.Clone(r.Context())
	r.URL.RawQuery = query
	if ref != nil {
		r.Header.Set("Referer", ref.String())
	}
	if sh.worker || isPage(r) {
		r.Header.Del("Accept-Encoding") // we have to read it
	}
	s.proxy(w, r, sess, cluster, name, &sh)
}

// isTypedRoot tells whether the user entered just the address of the console,
// or has it as a bookmark, rather than follow a link of some page.
func isTypedRoot(r *http.Request) bool {
	if r.URL.Path != "/" || r.URL.RawQuery != "" || !isNavigation(r) || r.Header.Get("Referer") != "" {
		return false
	}
	site := r.Header.Get("Sec-Fetch-Site") // missing on plain HTTP
	return site == "" || site == "none"
}

// loadsMore tells whether the answer may name further addresses, which will
// then have this one as their Referer. The rest is spared the redirect.
func loadsMore(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.Header.Get("Upgrade") != "" {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "": // plain HTTP
		return !strings.HasPrefix(r.Header.Get("Accept"), "image/")
	case "empty", "image", "font", "audio", "video", "track", "manifest", "report":
		return false
	}
	return true
}

// isPage tells whether the browser will show the answer, rather than hand it to
// a script.
func isPage(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Header.Get("Upgrade") != "" {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "": // plain HTTP
		return strings.Contains(r.Header.Get("Accept"), "text/html") && r.Header.Get("X-Requested-With") == ""
	case "document", "iframe", "frame", "embed", "object":
		return true
	}
	return false
}

func cookiePrefix(label string) string { return labelParam + "." + label + "." }

// keepCookies leaves only the cookies of one service, under their own names.
func keepCookies(h http.Header, label string) {
	var keep []string
	for _, line := range h.Values("Cookie") {
		for _, pair := range strings.Split(line, ";") {
			if c, ok := strings.CutPrefix(strings.TrimSpace(pair), cookiePrefix(label)); ok {
				keep = append(keep, c)
			}
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

// fixShared prepares a response for the shared address. r is the request as
// the service got it.
func (s *Server) fixShared(resp *http.Response, r *http.Request, sh *shared) error {
	h := resp.Header
	if !sh.marked {
		// The same address can mean another service the next time.
		h.Add("Vary", "Referer, Cookie")
	}
	// With the same policy as the console, a page could look into a console
	// window it opens, and take the token.
	h.Del("Cross-Origin-Opener-Policy")

	if u, err := url.Parse(h.Get("Location")); err == nil && h.Get("Location") != "" {
		if (u.Host == "" && u.Scheme == "" || strings.EqualFold(u.Host, r.Host)) && !strings.HasPrefix(u.Path, consolePath) {
			h.Set("Location", mark(h.Get("Location"), sh.label))
		}
	}
	cookies := h.Values("Set-Cookie")
	h.Del("Set-Cookie")
	for _, c := range cookies {
		h.Add("Set-Cookie", cookiePrefix(sh.label)+strings.TrimSpace(c))
	}
	if p := h.Values("Referrer-Policy"); len(p) > 0 {
		h.Set("Referrer-Policy", referrerPolicy(strings.Join(p, ",")))
	}

	if v := h.Get("Refresh"); v != "" {
		h.Set("Refresh", markRefresh(v, sh.label, r.Host))
	}

	switch {
	case sh.worker && resp.StatusCode == http.StatusOK:
		// Not as a script of its own, which a Content-Security-Policy could refuse.
		if err := unzip(resp); err != nil {
			return err
		}
		resp.Body = readCloser{io.MultiReader(strings.NewReader(pageScriptFor(sh.label)), resp.Body), resp.Body}
	case isPage(r) && isHTML(resp):
		if err := unzip(resp); err != nil {
			return err
		}
		tag := `<script src="` + pageScriptURL(sh.label) + `"` + nonce(h) + `></script>`
		resp.Body = readCloser{&pageReader{src: resp.Body, tag: tag, label: sh.label, host: r.Host}, resp.Body}
		for _, name := range []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only"} {
			for i, v := range h.Values(name) {
				h[name][i] = allowScript(v, s.public.Scheme+"://"+r.Host+pageScript)
			}
		}
	default:
		return nil
	}
	resp.ContentLength = -1
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	return nil
}

// markRefresh is for "5; url=/path", which some browsers follow without a
// Referer.
func markRefresh(v, label, host string) string {
	return refreshURL.ReplaceAllStringFunc(v, func(m string) string {
		f := refreshURL.FindStringSubmatch(m)
		u, err := url.Parse(f[2])
		if err != nil || u.Host != "" && !strings.EqualFold(u.Host, host) || u.Host == "" && u.Scheme != "" {
			return m
		}
		return f[1] + mark(f[2], label)
	})
}

type readCloser struct {
	io.Reader
	io.Closer
}

// unzip is for servers that compress without being asked.
func unzip(resp *http.Response) error {
	if !strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		return nil
	}
	z, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	resp.Body = readCloser{z, resp.Body}
	resp.Header.Del("Content-Encoding")
	return nil
}

func isHTML(resp *http.Response) bool {
	h := resp.Header
	t := strings.ToLower(h.Get("Content-Type"))
	switch resp.StatusCode {
	case http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusPartialContent, http.StatusNotModified:
		return false
	}
	enc := strings.ToLower(h.Get("Content-Encoding"))
	return strings.HasPrefix(t, "text/html") && !strings.Contains(t, "utf-16") && (enc == "" || enc == "identity" || enc == "gzip") &&
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Get("Content-Disposition"))), "attachment")
}

// referrerPolicy is the closest one that still tells us the address. Other
// sites learn no more than before.
func referrerPolicy(p string) string {
	list := strings.Split(p, ",")
	switch strings.ToLower(strings.TrimSpace(list[len(list)-1])) {
	case "no-referrer":
		return "same-origin"
	case "origin", "strict-origin":
		return "strict-origin-when-cross-origin"
	}
	return p
}

var nonceRE = regexp.MustCompile(`'nonce-([A-Za-z0-9+/_=-]+)'`)

func nonce(h http.Header) string {
	if m := nonceRE.FindStringSubmatch(strings.Join(h.Values("Content-Security-Policy"), ",")); m != nil {
		return ` nonce="` + m[1] + `"`
	}
	return ""
}

// allowScript lets a Content-Security-Policy accept page.js.
func allowScript(csp, script string) string {
	policies := strings.Split(csp, ",")
	for i, policy := range policies {
		directives := strings.Split(policy, ";")
		best, rank := -1, 0
		for j, d := range directives {
			f := strings.Fields(d)
			if len(f) == 0 {
				continue
			}
			if n := map[string]int{"default-src": 1, "script-src": 2, "script-src-elem": 3}[strings.ToLower(f[0])]; n > rank {
				best, rank = j, n
			}
		}
		if best < 0 {
			continue
		}
		var keep []string
		for _, f := range strings.Fields(directives[best]) {
			if !strings.EqualFold(f, "'none'") {
				keep = append(keep, f)
			}
		}
		directives[best] = " " + strings.Join(append(keep, script), " ")
		policies[i] = strings.TrimSpace(strings.Join(directives, ";"))
	}
	return strings.Join(policies, ", ")
}

// pageReader adds the script to a page, and keeps the page from hiding where
// its requests come from. It passes on what it has as early as it can, for
// pages that show progress.
type pageReader struct {
	src         io.Reader
	label, host string
	tag         string // cleared once written
	in          []byte // read, but not looked at
	out         []byte
	err         error
	chunk       [32 << 10]byte
}

// tagMax limits how long to wait for the end of a tag.
const tagMax = 64 << 10

var (
	// Nothing may come before the doctype.
	beforeScript = regexp.MustCompile(`(?is)^\x{FEFF}?(?:\s+|<!--.*?-->|<!doctype[^>]*>|<\?[^>]*>|<html(?:\s[^>]*)?>)*(?:<head(?:\s[^>]*)?>)?`)
	referrerTag  = regexp.MustCompile(`(?i)<(?:a|area|img|iframe|link|script)\s[^<>]*\sreferrerpolicy\s*=[^<>]*>|<meta\s[^<>]*\bname\s*=\s*["']?referrer\b[^<>]*>`)
	refreshTag   = regexp.MustCompile(`(?i)<meta\s[^<>]*\bhttp-equiv\s*=\s*["']?refresh\b[^<>]*>`)
	refreshURL   = regexp.MustCompile(`(?i)(\d\s*[;,]\s*(?:url\s*=\s*)?["']?)([^"'<>\s]+)`)
	policyAttr   = regexp.MustCompile(`(?i)(\s)referrerpolicy\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'>]+)`)
)

func (p *pageReader) Read(b []byte) (int, error) {
	for len(p.out) == 0 {
		if p.err != nil {
			return 0, p.err
		}
		n, err := p.src.Read(p.chunk[:])
		p.in, p.err = append(p.in, p.chunk[:n]...), err
		end := len(p.in)
		// Wait for the rest of a tag.
		if i := bytes.LastIndexByte(p.in, '<'); err == nil && i > bytes.LastIndexByte(p.in, '>') && end-i < tagMax {
			end = i
		}
		if p.tag != "" {
			i := len(beforeScript.Find(p.in[:end]))
			rest := p.in[i:end]
			// What follows might still belong to the beginning.
			if err == nil && end < tagMax && (end < 3 || len(rest) == 0 || bytes.HasPrefix(rest, []byte("<!--")) && !bytes.Contains(rest, []byte("-->"))) {
				continue
			}
			if utf16 := bytes.HasPrefix(p.in, []byte("\xfe\xff")) || bytes.HasPrefix(p.in, []byte("\xff\xfe")); !utf16 {
				p.out = append(append(p.out, p.in[:i]...), p.tag...)
				p.in, end = p.in[i:], end-i
			}
			p.tag = ""
		}
		page := refreshTag.ReplaceAllFunc(p.in[:end], func(tag []byte) []byte {
			return []byte(markRefresh(string(tag), p.label, p.host))
		})
		p.out = append(p.out, referrerTag.ReplaceAllFunc(page, func(tag []byte) []byte {
			if bytes.EqualFold(tag[:5], []byte("<meta")) {
				return []byte(`<meta name="referrer" content="same-origin">`)
			}
			return policyAttr.ReplaceAll(tag, []byte(`${1}referrerpolicy="same-origin"`))
		})...)
		p.in = append(p.in[:0], p.in[end:]...)
	}
	n := copy(b, p.out)
	p.out = p.out[n:]
	return n, nil
}

func (s *Server) handlePageScript(w http.ResponseWriter, r *http.Request) {
	label := r.URL.Query().Get("s")
	if _, _, ok := parseLabel(label); !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // see pageScriptURL
	_, _ = io.WriteString(w, pageScriptFor(label))
}
