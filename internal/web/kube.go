package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/kube"
)

// kubeURL is a path of the API server behind the service, for s.transport.
func (t *webTerm) kubeURL(segments ...string) *url.URL {
	u := &url.URL{Scheme: "http", Host: poolHost(t.cluster, t.service, t.sess, t.by), Path: "/"}
	return u.JoinPath(escaped(segments)...)
}

func escaped(segments []string) []string {
	out := make([]string, len(segments))
	for i, s := range segments {
		out[i] = url.PathEscape(s)
	}
	return out
}

// runKube keeps a session open whose id allows requests to handleKube.
func (s *Server) runKube(t *webTerm, clusterName, name string) error {
	ctx, cancel := context.WithTimeout(t.ctx, 25*time.Second)
	defer cancel()
	if _, err := t.recv(ctx); err != nil {
		return err
	}
	version, err := kube.Version(ctx, s.transport, t.kubeURL("version").String())
	if err != nil {
		return err
	}
	if err := t.open(); err != nil {
		return err
	}
	defer t.rec.close()
	t.kube = true
	defer t.register()()
	defer t.transfers.stop()
	if err := t.live(termMsg{Type: "ready", ID: t.id, Message: version}, true, func(websocket.MessageType, []byte) {}); err != nil {
		return err
	}
	<-t.ctx.Done() // the browser has left
	return nil
}

// handleKube passes requests of the console on to the API server.
func (s *Server) handleKube(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	read := r.Method == http.MethodGet
	if !read && !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	t := s.files.term(r.PathValue("id"), sess)
	if t == nil || !t.kube {
		http.Error(w, "会话已结束，请重新连接", http.StatusNotFound)
		return
	}
	// Unlike other sessions, this one has no connection that ends when the
	// service changes.
	if svc := s.cluster.Service(t.cluster, t.service); svc != nil && !sess.mayUse(svc) {
		http.Error(w, "当前账号无权使用该服务", http.StatusForbidden)
		return
	}
	needed := map[string]permission{http.MethodGet: k8sRead, http.MethodDelete: k8sDelete}[r.Method]
	if needed == "" {
		needed = k8sWrite
	}
	segments := strings.Split(r.PathValue("path"), "/")
	if sess.can(needed) && slices.Contains(segments, "secrets") {
		needed = k8sSecrets // as well
	}
	if !sess.can(needed) {
		t.audit(auditEvent{Action: auditK8s, Detail: r.Method + " /" + r.PathValue("path"), Result: errNo(needed).Error(), Failed: true})
		http.Error(w, errNo(needed).Error(), http.StatusForbidden)
		return
	}
	sub, ok := checkKubePath(segments)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target := t.kubeURL(segments...)
	target.RawQuery = r.URL.RawQuery
	what := r.Method + " " + target.Path
	accept := r.Header.Get("Accept")
	// Changes, logs and secrets are worth a line.
	noted := !read || sub == "log"
	if read && slices.Contains(segments, "secrets") {
		noted = true
		if q, err := url.ParseQuery(r.URL.RawQuery); err == nil && !q.Has("includeObject") && strings.Contains(accept, "as=Table") {
			// The overview, which refreshes every few seconds: once is enough. We
			// insist on a table, as anything else would contain the secrets.
			accept = "application/json;as=Table;v=v1;g=meta.k8s.io"
			_, seen := t.kubeLists.LoadOrStore(target.Path, true)
			noted = !seen
		}
	}
	if noted {
		if err := t.note("> " + what); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	ctx, end, ok := t.transfers.begin(cluster.WithActor(r.Context(), t.by))
	if !ok {
		http.Error(w, "会话已结束，请重新连接", http.StatusNotFound)
		return
	}
	defer end()
	(&httputil.ReverseProxy{
		Transport:     s.transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL, p.Out.Host = target, ""
			h := http.Header{}
			if accept != "" {
				h.Set("Accept", accept)
			}
			if v := p.In.Header.Get("Content-Type"); v != "" {
				h.Set("Content-Type", v)
			}
			p.Out.Header = h
		},
		ModifyResponse: func(res *http.Response) error {
			if noted {
				t.audit(auditEvent{Action: auditK8s, Detail: what, Result: strconv.Itoa(res.StatusCode), Failed: res.StatusCode >= 400})
				if err := t.note(fmt.Sprintf("%d %s", res.StatusCode, http.StatusText(res.StatusCode))); err != nil {
					return err
				}
				s.log.Info("kubernetes request", "user", sess.user, "remote", clientIP(r), "cluster", t.cluster, "service", t.service, "request", what, "status", res.StatusCode)
			}
			// The content comes from elsewhere but shares the console's origin.
			typ := res.Header.Get("Content-Type")
			if !strings.HasPrefix(typ, "application/json") && !strings.HasPrefix(typ, "application/yaml") {
				typ = "text/plain; charset=utf-8"
			}
			res.Header = http.Header{"Content-Type": {typ}, "Cache-Control": {"no-store"}}
			// To the console a 401 means that its own login is over.
			if res.StatusCode == http.StatusUnauthorized {
				res.StatusCode = http.StatusForbidden
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if noted {
				t.audit(auditEvent{Action: auditK8s, Detail: what, Result: err.Error(), Failed: true})
			}
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}).ServeHTTP(w, r.WithContext(ctx))
}

// checkKubePath finds the subresource of an API path. Those that open
// connections into pods are refused: runPod records what is done with them.
func checkKubePath(p []string) (sub string, ok bool) {
	if slices.ContainsFunc(p, func(s string) bool { return s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\") }) {
		return "", false
	}
	switch {
	case p[0] == "api" && len(p) <= 2, p[0] == "apis" && len(p) <= 3:
		return "", true
	case p[0] == "api":
		p = p[2:]
	case p[0] == "apis":
		p = p[3:]
	default:
		return "", false
	}
	if p[0] == "watch" || p[0] == "proxy" { // old forms
		return "", false
	}
	if p[0] == "namespaces" && len(p) > 2 && p[2] != "status" && p[2] != "finalize" {
		p = p[2:]
	}
	if len(p) < 3 {
		return "", true
	}
	return p[2], len(p) == 3 && !slices.Contains([]string{"proxy", "exec", "attach", "portforward"}, p[2])
}

// Channels of a "v4.channel.k8s.io" WebSocket, the first byte of its messages.
const (
	podStdin  = 0
	podError  = 3 // a Status once the command has ended
	podResize = 4
)

// Prefers bash, like most people would.
var podShell = []string{"sh", "-c", "TERM=xterm-256color; export TERM; command -v bash >/dev/null 2>&1 && exec bash; exec sh"}

// runPod opens a shell in a container.
func (s *Server) runPod(t *webTerm, clusterName, name, namespace, pod, container string) error {
	ctx, cancel := context.WithTimeout(t.ctx, 25*time.Second)
	defer cancel()
	start, err := t.recv(ctx)
	if err != nil {
		return err
	}
	segments := []string{"api", "v1", "namespaces", namespace, "pods", pod}
	if _, ok := checkKubePath(segments); !ok {
		return errors.New("Pod 名称无效")
	}
	u := t.kubeURL(append(segments, "exec")...)
	q := url.Values{"stdin": {"true"}, "stdout": {"true"}, "tty": {"true"}, "command": podShell}
	if container != "" {
		q.Set("container", container)
	}
	u.RawQuery = q.Encode()
	ws, res, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: s.transport}, Subprotocols: []string{"v4.channel.k8s.io"},
	})
	if err != nil {
		var st struct{ Message string }
		if res != nil && res.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
			if json.Unmarshal(b, &st) == nil && st.Message != "" {
				return errors.New(st.Message)
			}
		}
		return fmt.Errorf("无法打开容器终端：%w", err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(16 << 20) // more than there ever is at once
	p := &podConn{ctx: t.ctx, ws: ws}
	if err := p.resize(clampSize(start.Cols, start.Rows)); err != nil {
		return err
	}
	return t.interact(start, p, p.resize, p, func() (int, error) { return p.run(t) })
}

type podConn struct {
	ctx context.Context
	ws  *websocket.Conn
}

func (p *podConn) send(channel byte, b []byte) error {
	return p.ws.Write(p.ctx, websocket.MessageBinary, append([]byte{channel}, b...))
}

func (p *podConn) Write(b []byte) (int, error) { return len(b), p.send(podStdin, b) }

func (p *podConn) Close() error { return p.ws.CloseNow() }

func (p *podConn) resize(cols, rows int) error {
	b, _ := json.Marshal(map[string]int{"Width": cols, "Height": rows})
	return p.send(podResize, b)
}

func (p *podConn) run(w io.Writer) (int, error) {
	for {
		_, b, err := p.ws.Read(p.ctx)
		if err != nil {
			return -1, err
		}
		if len(b) < 2 {
			continue
		}
		if b[0] != podError {
			if _, err := w.Write(b[1:]); err != nil {
				return -1, err
			}
			continue
		}
		var st struct {
			Status, Message string
			Details         struct {
				Causes []struct{ Reason, Message string }
			}
		}
		if err := json.Unmarshal(b[1:], &st); err != nil {
			return -1, err
		}
		if st.Status == "Success" {
			return 0, nil
		}
		for _, c := range st.Details.Causes {
			if c.Reason == "ExitCode" {
				var code int
				_, err := fmt.Sscan(c.Message, &code)
				return code, err
			}
		}
		_, _ = io.WriteString(w, strings.ReplaceAll(st.Message, "\n", "\r\n")+"\r\n")
		return -1, errors.New(st.Message)
	}
}
