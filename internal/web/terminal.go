package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/guard"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/terminal"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// Includes the time the user needs to confirm a new host key.
const sshHandshakeTimeout = 2 * time.Minute

// Terminal protocol: binary messages carry raw terminal bytes in both
// directions, text messages carry this JSON envelope.
type termMsg struct {
	Type string `json:"type"` // start, accept, resize, ping, ack | hostkey, ready, pong, error, exit, gone

	// start
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"privateKey,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`

	// start, resize
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`

	ID      string `json:"id,omitempty"`      // ready: names the terminal in requests for files
	Message string `json:"message,omitempty"` // hostkey fingerprint, error or exit text

	// ready after the browser came back, see attach. Replay bytes or messages
	// follow, which start at Base. Reset is set if they don't continue what the
	// browser has.
	Resumed bool  `json:"resumed,omitempty"`
	Reset   bool  `json:"reset,omitempty"`
	Base    int64 `json:"base,omitempty"`
	Replay  int64 `json:"replay,omitempty"`
	Got     int64 `json:"got,omitempty"` // also pong: messages received from the browser

	// FilesOnly: ready, but there is no terminal, only files.
	FilesOnly bool `json:"filesOnly,omitempty"`
}

// The origin is checked before, together with the token.
var acceptOptions = &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{terminalProtocol}}

const readLimit = 1 << 20

func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.Query().Has("resume") {
		s.handleResume(w, r, sess)
		return
	}
	sess.touch()
	clusterName, name := r.URL.Query().Get("cluster"), r.URL.Query().Get("service")
	run, label, opened := s.runSSH, name, auditTerminal
	svc := s.cluster.Service(clusterName, name)
	switch {
	case svc == nil:
		http.Error(w, "no such terminal", http.StatusNotFound)
		return
	case svc.Type == pb.ServiceType_SERVICE_TYPE_TERMINAL:
		run = s.runTerminal
	case svc.Type == pb.ServiceType_SERVICE_TYPE_MYSQL, svc.Type == pb.ServiceType_SERVICE_TYPE_POSTGRES:
		run, opened = s.runDatabase, auditSQLOpen
	case svc.Type == pb.ServiceType_SERVICE_TYPE_K8S:
		run, opened = s.runKube, auditK8sOpen
		if pod := r.URL.Query().Get("pod"); pod != "" {
			run = func(t *webTerm, clusterName, name string) error {
				return s.runPod(t, clusterName, name, r.URL.Query().Get("namespace"), pod, r.URL.Query().Get("container"))
			}
			label += "/" + pod
			opened = auditTerminal
		}
	case svc.Type != pb.ServiceType_SERVICE_TYPE_SSH:
		http.Error(w, "no such terminal", http.StatusNotFound)
		return
	}
	filesOnly := false
	if opened == auditTerminal && !sess.can(terminalOpen) && svc.Type != pb.ServiceType_SERVICE_TYPE_K8S {
		filesOnly, opened = true, auditFileOpen
	}
	if !sess.mayUse(svc) || opened == auditTerminal && !sess.can(terminalOpen) {
		s.noteDenied(r, sess, clusterName, name)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, acceptOptions)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(readLimit)

	t := &webTerm{id: newID(), sess: sess, cluster: clusterName, service: name, by: cluster.Actor{User: sess.user, Address: clientIP(r)}, ws: ws, login: svc.Target, filesOnly: filesOnly, translate: translator(r)}
	t.audit = func(e auditEvent) {
		e.Cluster, e.Service, e.Type = clusterName, label, serviceType(svc)
		if t.rec != nil {
			e.Recording, e.FilesOnly = t.rec.info.ID, t.filesOnly
		}
		s.note(r, sess, e)
	}
	t.record = func(cols, rows int) error {
		var err error
		if t.rec, err = s.recordings.start(recordingInfo{
			User: sess.user, Account: sess.account, Cluster: clusterName, Service: label, Type: serviceType(svc), Remote: clientIP(r), FilesOnly: t.filesOnly,
		}, cols, rows); err != nil {
			return fmt.Errorf("无法保存会话录像：%w", err)
		}
		t.audit(auditEvent{Action: opened, Detail: t.login})
		return nil
	}
	t.ctx, t.cancel = context.WithCancel(cluster.WithActor(sess.ctx, t.by)) // logout ends the terminal
	defer t.cancel()
	t.att.wait = s.resumeTime
	t.register = func() func() { return s.files.register(t) }
	if err := run(t, clusterName, name); err != nil && t.ctx.Err() == nil {
		s.log.Info("terminal failed", "cluster", clusterName, "service", name, "err", err)
		if t.rec == nil {
			t.audit(auditEvent{Action: opened, Detail: t.login, Result: err.Error(), Failed: true})
		}
		_ = t.send(termMsg{Type: "error", Message: err.Error()})
	}
	ws.Close(websocket.StatusNormalClosure, "")
}

type webTerm struct {
	id               string
	sess             *session
	cluster, service string
	by               cluster.Actor

	ws     *websocket.Conn // that opened the session; once it runs, see att
	att    attachment
	ctx    context.Context
	cancel context.CancelFunc

	login  string                     // as whom and where, for the audit log
	audit  func(e auditEvent)         // adds an event of this session
	record func(cols, rows int) error // sets rec
	rec    *recorder                  // set once the session has begun
	full   atomic.Bool                // rec takes no more
	// endShell makes interact return.
	endShell func()
	kube     bool // allows requests to Kubernetes
	// filesOnly is for users who must not open terminals.
	filesOnly bool
	guard     *guard.Terminal     // checks what is typed; nil if everything is allowed
	translate func(string) string // to the user's language
	// kubeLists are the overviews of secrets already noted in the recording.
	kubeLists sync.Map

	openFiles func(context.Context) (*sftp.Client, error)
	register  func() (unregister func()) // allows file transfers
	transfers transfers
	sftpMu    sync.Mutex
	sftp      *sftp.Client // see sftpClient
}

func (t *webTerm) send(m termMsg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return t.ws.Write(t.ctx, websocket.MessageText, b)
}

func (t *webTerm) recv(ctx context.Context) (termMsg, error) {
	var m termMsg
	_, b, err := t.ws.Read(ctx)
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

// Write records terminal output and sends it.
func (t *webTerm) Write(p []byte) (int, error) {
	if t.guard != nil {
		t.guard.Output(p)
	}
	if err := t.rec.output(p); errors.Is(err, errRecordingFull) {
		t.full.Store(true)
		t.endShell() // the user is told why
		return 0, err
	} else if err != nil {
		// Nobody works unrecorded because the disk is full.
		t.cancel()
		return 0, fmt.Errorf("recording: %w", err)
	}
	if err := t.output(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// exit ends the session with a message, unless there is a better one.
func (t *webTerm) exit(msg string) error {
	if t.full.Load() {
		msg = errRecordingFull.Error()
	}
	return t.finish(termMsg{Type: "exit", Message: msg})
}

// runTerminal attaches to a terminal that the owning cluster has already opened
// and logged in.
func (s *Server) runTerminal(t *webTerm, clusterName, name string) error {
	ctx, cancel := context.WithTimeout(t.ctx, 20*time.Second)
	defer cancel()
	start, err := t.recv(ctx)
	if err != nil {
		return err
	}
	t.openFiles = func(ctx context.Context) (*sftp.Client, error) {
		conn, err := s.cluster.DialFiles(ctx, clusterName, name)
		if err != nil {
			return nil, err
		}
		return newSFTP(ctx, conn)
	}
	if t.filesOnly {
		return t.onlyFiles(start, func() { <-t.ctx.Done() })
	}
	conn, err := s.cluster.Dial(ctx, clusterName, name)
	if err != nil {
		return err
	}
	defer conn.Close()
	c := terminal.NewClient(conn)
	if err := c.Resize(clampSize(start.Cols, start.Rows)); err != nil {
		return err
	}
	return t.interact(start, c, c.Resize, conn, func() (int, error) { return c.Run(t) })
}

func (s *Server) runSSH(t *webTerm, clusterName, name string) error {
	hsCtx, hsCancel := context.WithTimeout(t.ctx, sshHandshakeTimeout)
	defer hsCancel()

	start, err := t.recv(hsCtx)
	if err != nil {
		return err
	}
	if start.Type != "start" || start.Username == "" {
		return errors.New("请输入用户名")
	}
	t.login = start.Username + "@" + t.login
	methods, err := authMethods(start)
	if err != nil {
		return err
	}
	cfg := &ssh.ClientConfig{User: start.Username, Auth: methods}
	svc := s.cluster.Service(clusterName, name)
	if svc == nil {
		return errors.New("服务不存在或已被删除")
	}
	id := s.hostKeyID(clusterName, svc)
	cfg.HostKeyAlgorithms = s.hostKeys.Algorithms(id)
	cfg.HostKeyCallback = func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if known := s.hostKeys.Get(id); known != "" {
			if known == hostkeys.Marshal(key) {
				return s.upgradeHostKey(clusterName, svc, key)
			}
			return fmt.Errorf("主机密钥已变更，可能存在中间人攻击！当前指纹 %s。如确认是服务器重装等正常变更，请由管理员在“服务”页面重置 %s 的主机指纹",
				ssh.FingerprintSHA256(key), name)
		}
		// Credentials are only sent after this returns.
		if err := t.send(termMsg{Type: "hostkey", Message: key.Type() + " " + ssh.FingerprintSHA256(key)}); err != nil {
			return err
		}
		if m, err := t.recv(hsCtx); err != nil || m.Type != "accept" {
			return errors.New("主机密钥未经确认")
		}
		return s.hostKeys.Set(id, key)
	}

	conn, err := s.cluster.Dial(hsCtx, clusterName, name)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(hsCtx, func() { conn.Close() })
	sc, chans, reqs, err := ssh.NewClientConn(conn, name, cfg)
	if err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			return errors.New("SSH 认证失败：用户名、密码或私钥不正确")
		}
		return err
	}
	if !stop() {
		return hsCtx.Err()
	}
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	t.openFiles = func(context.Context) (*sftp.Client, error) {
		c, err := sftp.NewClient(client, sftpOptions...)
		if err != nil {
			return nil, fmt.Errorf("目标服务器未启用 SFTP：%w", err)
		}
		return c, nil
	}
	if t.filesOnly {
		defer context.AfterFunc(t.ctx, func() { client.Close() })()
		return t.onlyFiles(start, func() { _ = client.Wait() })
	}

	sh, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sh.Close()
	cols, rows := clampSize(start.Cols, start.Rows)
	if err := sh.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		return fmt.Errorf("request pty: %w", err)
	}
	stdin, err := sh.StdinPipe()
	if err != nil {
		return err
	}
	resize := func(cols, rows int) error { return sh.WindowChange(rows, cols) }
	sh.Stdout, sh.Stderr = t, t
	return t.interact(start, stdin, resize, client, func() (int, error) {
		// Started only now that the recording is ready for its output.
		err := sh.Shell()
		if err == nil {
			err = sh.Wait()
		}
		var exit *ssh.ExitError
		if errors.As(err, &exit) {
			return exit.ExitStatus(), nil
		}
		return 0, err
	})
}

// onlyFiles lets the user work with files until wait returns.
func (t *webTerm) onlyFiles(start termMsg, wait func()) error {
	// Now, because errors are easier to understand before anything is there.
	if err := t.withFiles(func(context.Context, *sftp.Client) error { return nil }); err != nil {
		return err
	}
	defer t.closeFiles()
	if err := t.record(clampSize(start.Cols, start.Rows)); err != nil {
		return err
	}
	defer t.rec.close()
	if err := t.note("（仅文件访问）"); err != nil {
		return err
	}
	defer t.register()()
	if err := t.live(termMsg{Type: "ready", ID: t.id, FilesOnly: true}, false, func(websocket.MessageType, []byte) {}); err != nil {
		return err
	}
	wait()
	return t.finish(termMsg{Type: "exit", Message: "连接已断开"})
}

// typed passes on what the user types. Commands that they must not run are
// stopped as far as we can tell, see package guard.
func (t *webTerm) typed(b []byte, stdin io.Writer) error {
	send := func(b []byte) error {
		_, err := stdin.Write(b)
		return err
	}
	if t.guard == nil {
		return send(b)
	}
	return t.guard.Input(b, send, func(c guard.Blocked) {
		var missing, shown []string
		for _, p := range []struct {
			level  access.Level
			needed permission
		}{{access.Write, terminalWrite}, {access.Delete, terminalDelete}} {
			if c.Does&p.level != 0 && !t.sess.can(p.needed) {
				missing = append(missing, p.needed.String())
				shown = append(shown, t.translate(p.needed.String()))
			}
		}
		command := c.Command
		if command == "" {
			command = "（未回显的输入）"
		}
		t.audit(auditEvent{Action: auditBlocked, Detail: command, Result: "缺少权限：" + strings.Join(missing, "、"), Failed: true})
		_, _ = fmt.Fprintf(t, "\r\n\x1b[33m"+t.translate("[已拦截] 当前账号缺少权限：%s")+"\x1b[0m\r\n", strings.Join(shown, ", "))
	})
}

// interact connects the browser to a running shell until wait returns. Closing
// the shell must make wait return.
func (t *webTerm) interact(start termMsg, stdin io.Writer, resize func(cols, rows int) error, shell io.Closer, wait func() (int, error)) error {
	cols, rows := clampSize(start.Cols, start.Rows)
	if err := t.record(cols, rows); err != nil {
		return err
	}
	if deny := t.sess.denied(terminalWrite, terminalDelete); deny != 0 {
		t.guard = guard.NewTerminal(cols, rows, deny)
	}
	t.endShell = func() { shell.Close() }
	endRecording := sync.OnceFunc(t.rec.close)
	defer endRecording()
	defer t.register()()
	defer t.closeFiles() // while the connection still allows cleaning up
	defer context.AfterFunc(t.ctx, func() {
		t.closeFiles()
		shell.Close()
	})()
	if err := t.live(termMsg{Type: "ready", ID: t.id}, false, func(typ websocket.MessageType, b []byte) {
		if typ == websocket.MessageBinary {
			t.sess.touch()
			if err := t.typed(b, stdin); err != nil {
				shell.Close()
			}
			return
		}
		var m termMsg
		if json.Unmarshal(b, &m) == nil && m.Type == "resize" {
			cols, rows := clampSize(m.Cols, m.Rows)
			if t.att.takeRedraw() {
				_ = resize(cols, rows+1)
				time.Sleep(50 * time.Millisecond)
			}
			_ = resize(cols, rows)
			_ = t.rec.resize(cols, rows)
			if t.guard != nil {
				t.guard.Resize(cols, rows)
			}
		}
	}); err != nil {
		return err
	}

	code, err := wait()
	msg := "会话已结束"
	if err != nil {
		msg = "连接已断开"
	} else if code != 0 {
		msg = fmt.Sprintf("会话已结束（退出码 %d）", code)
	}
	t.closeFiles()
	endRecording()
	return t.exit(msg)
}

func authMethods(m termMsg) ([]ssh.AuthMethod, error) {
	var out []ssh.AuthMethod
	if m.PrivateKey != "" {
		key := []byte(strings.TrimSpace(m.PrivateKey) + "\n")
		signer, err := ssh.ParsePrivateKey(key)
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			if m.Passphrase == "" {
				return nil, errors.New("该私钥已加密，请填写私钥口令")
			}
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(m.Passphrase))
		}
		if err != nil {
			return nil, fmt.Errorf("无法读取私钥：%w", err)
		}
		out = append(out, ssh.PublicKeys(signer))
	}
	if m.Password != "" {
		out = append(out, terminal.PasswordAuth(m.Password)...)
	}
	if len(out) == 0 {
		return nil, errors.New("请输入密码或私钥")
	}
	return out, nil
}

func clampSize(cols, rows int) (int, int) {
	return min(max(cols, 10), 1000), min(max(rows, 2), 1000)
}
