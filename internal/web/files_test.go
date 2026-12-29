package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestFiles(t *testing.T) {
	e := newEnv(t, true)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	open := func(service string) (*websocket.Conn, string) {
		t.Helper()
		c := e.term(ctx, service)
		c.SetReadLimit(-1)
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"start","username":"root","password":"pw","cols":80,"rows":24}`))
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var m termMsg
			if typ != websocket.MessageText || json.Unmarshal(b, &m) != nil {
				continue
			}
			switch m.Type {
			case "hostkey":
				c.Write(ctx, websocket.MessageText, []byte(`{"type":"accept"}`))
			case "ready":
				go func() { // keep the output flowing
					for {
						if _, _, err := c.Read(ctx); err != nil {
							return
						}
					}
				}()
				return c, m.ID
			default:
				t.Fatalf("got %s", b)
			}
		}
	}
	prepare := func(id string, in map[string]any) (*http.Response, string) {
		t.Helper()
		b, _ := json.Marshal(in)
		res, body := e.do("POST", e.con+"/api/terminals/"+id+"/transfers", bytes.NewReader(b), "Origin", e.base)
		var out struct{ Ticket string }
		if res.StatusCode == http.StatusOK {
			json.Unmarshal([]byte(body), &out)
			body = e.con + "/api/transfers/" + out.Ticket
		}
		return res, strings.TrimSpace(body)
	}
	status := func(res *http.Response, body string, want int, text string) {
		t.Helper()
		if res.StatusCode != want || !strings.Contains(body, text) {
			t.Errorf("got %d %q, want %d %q", res.StatusCode, body, want, text)
		}
	}
	leftovers := func(dir string) bool {
		m, _ := filepath.Glob(filepath.Join(dir, ".hopgate-*"))
		return len(m) > 0
	}
	big := make([]byte, 5<<20+123)
	for i := range big {
		big[i] = byte(rand.Uint32())
	}

	// A local shell, SSH logged in by the cluster, and SSH logged in by the user.
	for _, service := range []string{"local", "managed", "shell"} {
		t.Run(service, func(t *testing.T) {
			dir := t.TempDir()
			_, id := open(service)
			for name, data := range map[string][]byte{"大 文件.bin": big, "empty": nil} {
				up := map[string]any{"upload": true, "path": dir, "name": name}
				res, u := prepare(id, up)
				status(res, u, 200, "")
				res, body := e.do("PUT", u, bytes.NewReader(data), "Origin", e.base)
				status(res, body, 204, "")
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("uploaded %d bytes, %v", len(got), err)
				}
				res, body = e.do("PUT", u, strings.NewReader("again"), "Origin", e.base)
				status(res, body, 404, "") // single use

				res, u = prepare(id, map[string]any{"path": filepath.Join(dir, name)})
				status(res, u, 200, "")
				res, body = e.get(u)
				if res.StatusCode != 200 || body != string(data) || !strings.HasPrefix(res.Header.Get("Content-Disposition"), "attachment") {
					t.Errorf("downloaded %d, %d bytes, %v", res.StatusCode, len(body), res.Header)
				}
			}

			// Existing files are only replaced on request, and keep their mode.
			old, link := filepath.Join(dir, "old.sh"), filepath.Join(dir, "link")
			os.WriteFile(old, []byte("old"), 0o700)
			os.Symlink("old.sh", link)
			up := map[string]any{"upload": true, "path": dir, "name": "link"}
			res, body := prepare(id, up)
			status(res, body, 409, "已存在")
			up["overwrite"] = true
			res, u := prepare(id, up)
			status(res, u, 200, "")
			res, body = e.do("PUT", u, strings.NewReader("new"), "Origin", e.base)
			status(res, body, 204, "")
			st, _ := os.Stat(old)
			lst, _ := os.Lstat(link)
			if b, _ := os.ReadFile(old); string(b) != "new" || st.Mode().Perm() != 0o700 || lst.Mode()&os.ModeSymlink == 0 {
				t.Errorf("after overwriting: %q %v %v", b, st.Mode(), lst.Mode())
			}

			browse := func(action, p string) (*http.Response, string) {
				b, _ := json.Marshal(map[string]string{"path": p})
				return e.do("POST", e.con+"/api/terminals/"+id+"/files/"+action, bytes.NewReader(b), "Origin", e.base)
			}
			sub := filepath.Join(dir, "子 目录")
			res, body = browse("mkdir", sub)
			status(res, body, 200, "")
			res, body = browse("mkdir", sub)
			status(res, body, 409, "已存在")
			// Folders are uploaded file by file.
			res, u = prepare(id, map[string]any{"upload": true, "path": sub, "name": "a/b/c.txt"})
			status(res, u, 200, "")
			res, body = e.do("PUT", u, strings.NewReader("deep"), "Origin", e.base)
			status(res, body, 204, "")
			os.Symlink(dir, filepath.Join(sub, "loop"))
			res, body = browse("list", sub)
			status(res, body, 200, `"name":"a","dir":true`)
			status(res, body, 200, `"name":"loop","dir":false,"link":true`)
			res, body = browse("list", old)
			status(res, body, 200, `"file":true`)
			res, body = browse("list", "")
			status(res, body, 200, `"path":"/`)

			res, u = prepare(id, map[string]any{"path": sub})
			status(res, u, 200, "")
			res, body = e.get(u)
			z, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			if b, err := fs.ReadFile(z, "子 目录/a/b/c.txt"); string(b) != "deep" {
				t.Errorf("archive: %q %v", b, err)
			}
			if b, _ := fs.ReadFile(z, "未打包的文件.txt"); !strings.Contains(string(b), "loop") {
				t.Errorf("skipped: %q", b)
			}

			// Deleting does not follow links.
			res, body = browse("delete", sub)
			status(res, body, 200, "")
			if _, err := os.Stat(sub); err == nil {
				t.Error("directory still there")
			}
			if _, err := os.Stat(old); err != nil {
				t.Error("deleted through a link")
			}
			res, body = browse("delete", "/")
			status(res, body, 400, "不允许删除")
			res, body = prepare(id, map[string]any{"path": dir + "/missing"})
			status(res, body, 400, "不存在")
			res, body = prepare(id, map[string]any{"upload": true, "path": dir, "name": "../x"})
			status(res, body, 400, "文件名")
			if os.Getuid() != 0 {
				ro := filepath.Join(dir, "ro")
				os.Mkdir(ro, 0o500)
				res, body = prepare(id, map[string]any{"upload": true, "path": ro, "name": "x"})
				status(res, body, 400, "权限不足")
			}
			if leftovers(dir) {
				t.Error("temporary files left")
			}
		})
	}

	// An upload that breaks off, or whose terminal is closed, leaves nothing.
	dir := t.TempDir()
	for _, how := range []string{"browser", "terminal"} {
		for _, service := range []string{"local", "shell"} {
			c, id := open(service)
			res, u := prepare(id, map[string]any{"upload": true, "path": dir, "name": "partial"})
			status(res, u, 200, "")
			pr, pw := io.Pipe()
			reqCtx, abort := context.WithCancel(ctx)
			req, _ := http.NewRequestWithContext(reqCtx, "PUT", u, pr)
			req.ContentLength = int64(len(big))
			req.Header.Set("Origin", e.base)
			req.Header.Set(tokenHeader, e.token)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if res, err := e.client.Do(req); err == nil {
					res.Body.Close()
				}
			}()
			pw.Write(big[:1<<20])
			waitFor(t, func() bool { return leftovers(dir) })
			if how == "browser" {
				abort()
			} else {
				c.Close(closedByUser, "")
			}
			waitFor(t, func() bool { return !leftovers(dir) })
			if _, err := os.Stat(filepath.Join(dir, "partial")); err == nil {
				t.Errorf("%s, %s: partial file kept", how, service)
			}
			pw.CloseWithError(io.ErrClosedPipe)
			abort()
			<-done
		}
	}

	// Only for the session that opened the terminal, and only while it is open.
	c, id := open("local")
	file := filepath.Join(dir, "f")
	os.WriteFile(file, []byte("x"), 0o600)
	_, u := prepare(id, map[string]any{"path": file})
	jar, tok := e.client.Jar, e.token
	e.client.Jar, _ = cookiejar.New(nil)
	e.login()
	res, body := prepare(id, map[string]any{"path": file})
	status(res, body, 404, "")
	res, body = e.get(u)
	status(res, body, 404, "")
	e.client.Jar, e.token = jar, tok
	c.Close(closedByUser, "")
	waitFor(t, func() bool { res, _ := prepare(id, map[string]any{"path": file}); return res.StatusCode == 404 })

	// Everything is on record.
	_, body = e.get(e.con + "/api/recordings")
	for _, want := range []string{`大 文件.bin","bytes":5243003`, `"failed":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("recordings lack %s", want)
		}
	}
}
