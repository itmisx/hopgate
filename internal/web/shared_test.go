package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/config"
)

func TestMark(t *testing.T) {
	for _, c := range []struct{ addr, want string }{
		{"/", "/?_hg=app--a"},
		{"", "?_hg=app--a"},
		{"/x?", "/x?_hg=app--a"},
		{"/x?q=a;b&c=%zz", "/x?q=a;b&c=%zz&_hg=app--a"},
		{"next#top?x", "next?_hg=app--a#top?x"},
		{"/x?_hg=other--b&y", "/x?_hg=other--b&y"}, // a page sent it back
		{"/x?_hg=whatever", "/x?_hg=whatever&_hg=app--a"},
		{"/x?to=/y%3F_hg%3Dother--b", "/x?to=/y%3F_hg%3Dother--b&_hg=app--a"},
	} {
		if got := mark(c.addr, "app--a"); got != c.want {
			t.Errorf("mark(%q) = %q", c.addr, got)
		}
	}
	for _, c := range []struct {
		query, rest string
		want        shared
	}{
		{"", "", shared{}},
		{"_hg=app--a", "", shared{"app--a", false, true}},
		{"q=a;b&_hg=app--a&c=%zz&", "q=a;b&c=%zz&", shared{"app--a", false, true}},
		{"_hg=app--a.w&x", "x", shared{"app--a", true, true}},
		{"_hg=app--a&_hg=b--c", "", shared{"app--a", false, true}},
		{"_hg=app&x_hg=app--a&_hg=app--a.x&_hg=A--b", "_hg=app&x_hg=app--a&_hg=app--a.x&_hg=A--b", shared{}},
	} {
		if sh, rest := unmark(c.query); sh != c.want || rest != c.rest {
			t.Errorf("unmark(%q) = %+v %q", c.query, sh, rest)
		}
	}
}

func TestMarkRefresh(t *testing.T) {
	for in, want := range map[string]string{
		"5":                          "5",
		"0;url=/x?a":                 "0;url=/x?a&_hg=app--a",
		"0; URL='next#top'":          "0; URL='next?_hg=app--a#top'",
		"1, /x":                      "1, /x?_hg=app--a",
		"0;url=http://host:80/x":     "0;url=http://host:80/x?_hg=app--a",
		"0;url=https://example.com/": "0;url=https://example.com/",
		"0;url=mailto:a":             "0;url=mailto:a",
	} {
		if got := markRefresh(in, "app--a", "host:80"); got != want {
			t.Errorf("%q became %q", in, got)
		}
	}
}

func TestAllowScript(t *testing.T) {
	for in, want := range map[string]string{
		"default-src 'self'": "default-src 'self' S",
		"img-src *; default-src 'none'; script-src 'none'":       "img-src *; default-src 'none'; script-src S",
		"script-src 'self'; script-src-elem 'sha256-x'; a b":     "script-src 'self'; script-src-elem 'sha256-x' S; a b",
		"frame-ancestors 'self'":                                 "frame-ancestors 'self'",
		"default-src a, script-src b":                            "default-src a S, script-src b S",
		"upgrade-insecure-requests; Script-Src 'nonce-a' b.com;": "upgrade-insecure-requests; Script-Src 'nonce-a' b.com S;",
	} {
		if got := allowScript(in, "S"); got != want {
			t.Errorf("%q became %q", in, got)
		}
	}
}

func TestPageReader(t *testing.T) {
	long := strings.Repeat("a<b ", tagMax/2)
	for _, c := range []struct{ in, want string }{
		{"", "[]"},
		{"plain", "[]plain"},
		{"<p>x", "[]<p>x"},
		{"<!DOCTYPE html>\n<!-- <head> -->\n<html lang=en>\n<head data-x>\n<title>", "<!DOCTYPE html>\n<!-- <head> -->\n<html lang=en>\n<head data-x>[]\n<title>"},
		{"<!doctype html><title>x", "<!doctype html>[]<title>x"},
		{"<html><header>x</header>", "<html>[]<header>x</header>"},
		{"\ufeff<html><body>", "\ufeff<html>[]<body>"},
		{"\xff\xfe<\x00", "\xff\xfe<\x00"},
		{"<head><meta content='no-referrer' name=\"referrer\"><meta name=x>", `<head>[]<meta name="referrer" content="same-origin"><meta name=x>`},
		{`<META HTTP-EQUIV="Refresh" CONTENT="0;url=/x"><p content="0;url=/x">`, `[]<META HTTP-EQUIV="Refresh" CONTENT="0;url=/x?_hg=app--a"><p content="0;url=/x">`},
		{"<img src=a referrerPolicy=no-referrer alt=b>", `[]<img src=a referrerpolicy="same-origin" alt=b>`},
		{"<script>let referrerPolicy='no-referrer'; if (a<b) x.referrerpolicy=1</script>", "[]<script>let referrerPolicy='no-referrer'; if (a<b) x.referrerpolicy=1</script>"},
		{"\xc4\xe3\xba\xc3<b>\xc4", "[]\xc4\xe3\xba\xc3<b>\xc4"}, // GBK
		{long, "[]" + long},
	} {
		for name, src := range map[string]io.Reader{
			"at once": strings.NewReader(c.in), "in halves": iotest.HalfReader(strings.NewReader(c.in)),
			"by bytes": iotest.OneByteReader(strings.NewReader(c.in[:min(len(c.in), 300)])), "with EOF": iotest.DataErrReader(strings.NewReader(c.in)),
		} {
			if name == "by bytes" && len(c.in) > 300 {
				continue
			}
			got, err := io.ReadAll(&pageReader{src: src, tag: "[]", label: "app--a"})
			if string(got) != c.want || err != nil {
				t.Errorf("%.80q %s: %.200q %v", c.in, name, got, err)
			}
		}
	}

	// What has arrived is not held back.
	pr, pw := io.Pipe()
	defer pw.Close()
	go fmt.Fprint(pw, "<head></head>step 1<br>step 2")
	b := make([]byte, 100)
	if n, _ := (&pageReader{src: pr, tag: "[]"}).Read(b); string(b[:n]) != "<head>[]</head>step 1<br>step 2" {
		t.Errorf("got %q", b[:n])
	}
}

// Two services answer every request with their name.
func sharedEnv(t *testing.T, h func(name string, w http.ResponseWriter, r *http.Request)) *env {
	e := newEnv(t, false)
	for _, name := range []string{"one", "two"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(name, w, r) }))
		t.Cleanup(srv.Close)
		if err := e.ui.AddService(config.Service{Name: name, Type: "web", Target: srv.URL}); err != nil {
			t.Fatal(err)
		}
	}
	e.login()
	return e
}

func TestSharedServices(t *testing.T) {
	t.Parallel()
	e := sharedEnv(t, func(name string, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			w.Header().Add("Set-Cookie", "sid="+name+"; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "hopgate_session=evil; Path=/")
		}
		fmt.Fprintf(w, "%s %s cookie=%s referer=%s", name, r.RequestURI, r.Header.Get("Cookie"), strings.TrimPrefix(r.Header.Get("Referer"), "http://"+r.Host))
	})
	e.get(e.con + "/open/ui/one")
	e.get(e.con + "/open/ui/two") // from now on the last one

	const one, two = "_hg=one--ui", "_hg=two--ui"
	for _, c := range []struct {
		method, path, referer, dest string
		at, want                    string
	}{
		{"GET", "/login?" + one, "", "document", "/login?" + one, "one /login cookie= referer="},
		{"GET", "/login?" + two, "", "document", "/login?" + two, "two /login cookie= referer="},
		{"GET", "/?" + one, "", "document", "/?" + one, "one / cookie=sid=one referer="},
		// Told by the page, and redirected if it can load more.
		{"GET", "/a.js?x=1", "/p?q&" + one, "script", "/a.js?x=1&" + one, "one /a.js?x=1 cookie=sid=one referer=/p?q"},
		{"GET", "/b.css", "/a.css?" + one, "style", "/b.css?" + one, "one /b.css cookie=sid=one referer=/a.css"},
		{"GET", "/link", "/p?" + one, "document", "/link?" + one, "one /link cookie=sid=one referer=/p"},
		{"GET", "/pic", "/p?" + one, "image", "/pic", "one /pic cookie=sid=one referer=/p"},
		{"GET", "/api", "/p?" + one, "empty", "/api", "one /api cookie=sid=one referer=/p"},
		{"POST", "/api", "/p?" + one, "empty", "/api", "one /api cookie=sid=one referer=/p"},
		{"GET", "/plain", "/p?" + one, "", "/plain?" + one, "one /plain cookie=sid=one referer=/p"},
		// The address wins over the page: a link to another service.
		{"GET", "/x?" + two, "/p?" + one, "document", "/x?" + two, "two /x cookie=sid=two referer=/p"},
		// Firefox names modules by the address before the redirect, and the
		// answer to a form has none.
		{"GET", "/dep.js", "/a.js", "script", "/dep.js?" + one, "one /dep.js cookie=sid=one referer=/a.js"},
		{"POST", "/form", "/p?" + one, "document", "/form", "one /form cookie=sid=one referer=/p"},
		{"GET", "/pic", "/form", "image", "/pic", "one /pic cookie=sid=one referer=/form"},
		// Nothing is known.
		{"GET", "/pic", "", "image", "/pic", "two /pic cookie=sid=two referer="},
		{"GET", "/mark", "", "document", "/mark?" + two, "two /mark cookie=sid=two referer="},
	} {
		hdr := []string{"Accept", "*/*"}
		if c.referer != "" {
			hdr = append(hdr, "Referer", e.base+c.referer)
		}
		if c.dest != "" {
			hdr = append(hdr, "Sec-Fetch-Dest", c.dest)
		}
		resp, body := e.do(c.method, e.base+c.path, nil, hdr...)
		if strings.HasSuffix(c.want, "referer="+strings.Split(c.referer, "?")[0]) && c.at != c.path {
			// Go's client sets its own Referer when redirected.
			body, _, _ = strings.Cut(body, " referer=")
			c.want, _, _ = strings.Cut(c.want, " referer=")
		}
		if c.dest == "document" {
			_, body, _ = strings.Cut("</script>"+body, "</script>")
			if i := strings.LastIndex(body, "</script>"); i >= 0 {
				body = body[i+len("</script>"):]
			}
		}
		if at := strings.TrimPrefix(resp.Request.URL.String(), e.base); at != c.at || body != c.want {
			t.Errorf("%s %s of %q: at %s got %q, want %q", c.method, c.path, c.referer, at, body, c.want)
		}
		if v := resp.Header.Get("Vary"); (v == "") != strings.Contains(c.at, labelParam) {
			t.Errorf("%s: Vary %q", c.path, v)
		}
	}

	// Pages of others can only link to a service, not use it. The address they
	// link to stays ours.
	for _, c := range []struct {
		method, path string
		hdr          []string
		want         int
	}{
		{"POST", "/x?" + one, []string{"Origin", "http://evil.example"}, 403},
		{"POST", "/x?" + one, []string{"Origin", e.base, "Sec-Fetch-Site", "same-site"}, 403},
		{"GET", "/x?" + one, []string{"Origin", "http://evil.example", "Upgrade", "websocket", "Connection", "Upgrade"}, 403},
		{"POST", "/x?" + one, []string{"Origin", e.base}, 200},
		{"GET", "/x?" + one, []string{"Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}, 200},
	} {
		if resp, _ := e.do(c.method, e.base+c.path, nil, c.hdr...); resp.StatusCode != c.want {
			t.Errorf("%s %s %v: %d", c.method, c.path, c.hdr, resp.StatusCode)
		}
	}
	for _, path := range []string{"//evil.example/x", "///evil.example/x", "/%5Cevil.example/x"} {
		if resp, _ := e.do("GET", e.base+path, nil, "Sec-Fetch-Dest", "document"); resp.Request.URL.Host != strings.TrimPrefix(e.base, "http://") {
			t.Errorf("%s leads to %s", path, resp.Request.URL)
		}
	}

	// The bare address is that of the console when typed, but not in links.
	for _, c := range []struct {
		path string
		hdr  []string
		want string
	}{
		{"/", []string{"Sec-Fetch-Site", "none"}, "/@hopgate/"},
		{"/", nil, "/@hopgate/"}, // plain HTTP
		{"/x", []string{"Sec-Fetch-Site", "none"}, "/x?" + two},
		{"/?x", []string{"Sec-Fetch-Site", "none"}, "/?x&" + two},
		{"/?" + one, []string{"Sec-Fetch-Site", "none"}, "/?" + one},
		{"/", []string{"Sec-Fetch-Site", "same-origin"}, "/?" + two},
		{"/", []string{"Sec-Fetch-Site", "same-origin", "Referer", e.base + "/p?" + one}, "/?" + one},
		{"/", []string{"Referer", e.base + "/p?" + one}, "/?" + one},
	} {
		hdr := append([]string{"Accept", "text/html"}, c.hdr...)
		if len(c.hdr) > 0 && c.hdr[0] == "Sec-Fetch-Site" {
			hdr = append(hdr, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document")
		}
		resp, _ := e.do("GET", e.base+c.path, nil, hdr...)
		if at := strings.TrimPrefix(resp.Request.URL.String(), e.base); at != c.want {
			t.Errorf("%s %v leads to %s, want %s", c.path, c.hdr, at, c.want)
		}
	}

	// Other sites do not count.
	if _, body := e.do("GET", e.base+"/", nil, "Referer", "http://example.com/?"+one, "Sec-Fetch-Dest", "empty"); !strings.HasPrefix(body, "two ") {
		t.Errorf("referer of another site: %s", body)
	}
}

func TestSharedPages(t *testing.T) {
	t.Parallel()
	const page = "<!doctype html><html><head><title>x</title></head>"
	e := sharedEnv(t, func(name string, w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/csp":
			h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-abc'")
			h.Set("Referrer-Policy", "no-referrer")
		case "/gzip":
			h.Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			io.WriteString(z, page)
			z.Close()
			return
		case "/br":
			h.Set("Content-Encoding", "br")
		case "/file":
			h.Set("Content-Disposition", `Attachment; filename="a.html"`)
		case "/text":
			h.Set("Content-Type", "text/plain")
		case "/worker.js":
			h.Set("Content-Type", "text/javascript")
			io.WriteString(w, "work()")
			return
		case "/missing":
			w.WriteHeader(404)
		case "/length":
			h.Set("Content-Length", fmt.Sprint(len(page)))
		case "/encoding":
			page := "accepts " + r.Header.Get("Accept-Encoding")
			io.WriteString(w, page)
			return
		}
		io.WriteString(w, page)
	})
	get := func(path, dest string) (*http.Response, string) {
		return e.do("GET", e.base+path, nil, "Sec-Fetch-Dest", dest, "Accept-Encoding", "gzip, br")
	}
	src := pageScriptURL("one--ui")
	tag := `<script src="` + src + `"></script>`
	with := strings.Replace(page, "<head>", "<head>"+tag, 1)
	for path, want := range map[string]string{
		"/": with, "/gzip": with, "/missing": with, "/length": with, "/br": page, "/file": page, "/text": page,
		"/csp": strings.Replace(with, "></script>", ` nonce="abc"></script>`, 1), "/encoding": tag + "accepts ",
	} {
		if _, body := get(path+"?_hg=one--ui", "document"); body != want {
			t.Errorf("%s: %s", path, body)
		}
	}
	if _, body := get("/?_hg=one--ui", "empty"); body != page {
		t.Errorf("for a script: %s", body)
	}
	if _, body := get("/encoding?_hg=one--ui", "empty"); body != "accepts gzip, br" {
		t.Errorf("for a script: %s", body)
	}
	resp, _ := get("/csp?_hg=one--ui", "document")
	if p := resp.Header.Get("Content-Security-Policy"); p != "default-src 'none'; script-src 'nonce-abc' "+e.base+pageScript {
		t.Errorf("policy %s", p)
	}
	if p := resp.Header.Get("Referrer-Policy"); p != "same-origin" {
		t.Errorf("referrer policy %s", p)
	}

	for kind, want := range map[string]string{"": "work()", ".w": pageScriptFor("one--ui") + "work()"} {
		if _, body := get("/worker.js?_hg=one--ui"+kind, "worker"); body != want {
			t.Errorf("worker %q: %s", kind, body)
		}
	}

	resp, body := get(src, "script")
	if resp.StatusCode != 200 || !strings.Contains(body, "'one--ui'") || strings.Contains(body, "'LABEL'") {
		t.Errorf("script: %d %.600s", resp.StatusCode, body)
	}
	for _, s := range []string{"", "x", "a--b';alert(1)//"} {
		if resp, _ := get(pageScript+"?s="+strings.ReplaceAll(s, "'", "%27"), "script"); resp.StatusCode != 404 {
			t.Errorf("script for %q: %d", s, resp.StatusCode)
		}
	}
}

func TestSharedWebSocket(t *testing.T) {
	t.Parallel()
	e := sharedEnv(t, func(name string, w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.Write(r.Context(), websocket.MessageText, []byte(name+" "+r.RequestURI))
		c.Close(websocket.StatusNormalClosure, "")
	})
	e.get(e.con + "/open/ui/two")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, e.base+"/ws?a=1&_hg=one--ui", &websocket.DialOptions{
		HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {e.base}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, b, err := c.Read(ctx); !bytes.Equal(b, []byte("one /ws?a=1")) {
		t.Errorf("got %q %v", b, err)
	}
}

// The parameter is no way around the roles of a service.
func TestSharedNeedsRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	if err := e.ui.AddService(config.Service{Name: "secret", Type: "web", Target: e.plain.URL, AllowedRoles: []string{adminRole}}); err != nil {
		t.Fatal(err)
	}
	e.login()
	if resp, _ := e.get(e.base + "/x?_hg=secret--ui"); resp.StatusCode != 200 {
		t.Errorf("administrator: %d", resp.StatusCode)
	}
	var user struct{ Password string }
	if err := json.Unmarshal([]byte(e.manage(200, "POST", "/api/users", `{"name":"eve"}`)), &user); err != nil {
		t.Fatal(err)
	}
	e = e.browser()
	if code := e.loginAs("eve", user.Password); code != 200 {
		t.Fatal(code)
	}
	if code, b := e.post("/api/account/password/skip", "{}"); code != 204 {
		t.Fatal(code, b)
	}
	if resp, body := e.get(e.base + "/x?_hg=app--office"); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, body)
	}
	for _, h := range [][]string{{"Accept", "text/html"}, {"Referer", e.base + "/?_hg=secret--ui", "Sec-Fetch-Dest", "empty"}} {
		path := "/x?_hg=secret--ui"
		if h[0] == "Referer" {
			path = "/x"
		}
		if resp, _ := e.do("GET", e.base+path, nil, h...); resp.StatusCode != 403 {
			t.Errorf("%v: %d", h, resp.StatusCode)
		}
	}
}
