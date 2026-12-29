package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
)

// Files are accessed over SFTP with the account of an open terminal, and only
// while it is open. The browser first asks for a transfer, which reports most problems
// before any data flows, and then sends or fetches the file as a plain HTTP
// body. That way neither side has to keep it in memory.

const (
	sftpTimeout = 25 * time.Second // covers logging in
	ticketLife  = time.Minute
)

var sftpOptions = []sftp.ClientOption{sftp.UseConcurrentWrites(true)}

func newSFTP(ctx context.Context, conn net.Conn) (*sftp.Client, error) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c, err := sftp.NewClientPipe(conn, conn, sftpOptions...)
	if err == nil && !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// files knows the running sessions and the transfers prepared in them.
type files struct {
	mu      sync.Mutex
	terms   map[string]*webTerm
	tickets map[string]*ticket
}

type ticket struct {
	term      *webTerm
	upload    bool
	path      string
	dir       bool // download a directory as a zip archive
	overwrite bool
	expires   time.Time
}

func (f *files) register(t *webTerm) (unregister func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.terms == nil {
		f.terms, f.tickets = map[string]*webTerm{}, map[string]*ticket{}
	}
	f.terms[t.id] = t
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.terms, t.id)
		for id, tk := range f.tickets {
			if tk.term == t {
				delete(f.tickets, id)
			}
		}
	}
}

func (f *files) term(id string, sess *session) *webTerm {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.terms[id]; t != nil && t.sess == sess {
		return t
	}
	return nil
}

// add returns "" if the terminal has been closed in the meantime.
func (f *files) add(tk *ticket) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.terms[tk.term.id] != tk.term {
		return ""
	}
	now := time.Now()
	for id, old := range f.tickets {
		if now.After(old.expires) {
			delete(f.tickets, id)
		}
	}
	id := newID()
	tk.expires = now.Add(ticketLife)
	f.tickets[id] = tk
	return id
}

// take uses up a ticket.
func (f *files) take(id string, sess *session, upload bool) *ticket {
	f.mu.Lock()
	defer f.mu.Unlock()
	tk := f.tickets[id]
	if tk == nil || tk.term.sess != sess || tk.upload != upload || time.Now().After(tk.expires) {
		return nil
	}
	delete(f.tickets, id)
	return tk
}

// transfers are the running ones of a terminal. The zero value is ready.
type transfers struct {
	mu      sync.Mutex
	stopped bool
	cancels map[int]context.CancelFunc
	next    int
	wg      sync.WaitGroup
}

func (t *transfers) begin(ctx context.Context) (_ context.Context, end func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return nil, nil, false
	}
	if t.cancels == nil {
		t.cancels = map[int]context.CancelFunc{}
	}
	ctx, cancel := context.WithCancel(ctx)
	id := t.next
	t.next++
	t.cancels[id] = cancel
	t.wg.Add(1)
	return ctx, func() {
		cancel()
		t.mu.Lock()
		delete(t.cancels, id)
		t.mu.Unlock()
		t.wg.Done()
	}, true
}

// stop ends all transfers and gives them a moment to remove partial files.
func (t *transfers) stop() {
	t.mu.Lock()
	t.stopped = true
	for _, cancel := range t.cancels {
		cancel()
	}
	t.mu.Unlock()
	done := make(chan struct{})
	go func() { t.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

var (
	errClosed  = errors.New("终端已关闭")
	errExists  = errors.New("已存在同名文件")
	errExpired = errors.New("传输已失效，请重试")
)

// withFiles runs f with an SFTP connection. ctx ends when the terminal does.
func (t *webTerm) withFiles(f func(ctx context.Context, c *sftp.Client) error) error {
	ctx, end, ok := t.transfers.begin(context.Background())
	if !ok {
		return errClosed
	}
	defer end()
	c, err := t.sftpClient(ctx)
	if err != nil {
		return fmt.Errorf("无法访问文件：%w", err)
	}
	return f(ctx, c)
}

// sftpClient returns the terminal's connection for files. It is opened on first
// use and stays, as logging in for every click would be slow.
func (t *webTerm) sftpClient(ctx context.Context) (*sftp.Client, error) {
	t.sftpMu.Lock()
	defer t.sftpMu.Unlock()
	if t.sftp != nil {
		return t.sftp, nil
	}
	openCtx, cancel := context.WithTimeout(ctx, sftpTimeout)
	defer cancel()
	if t.openFiles == nil {
		return nil, errors.New("该服务不支持文件操作")
	}
	c, err := t.openFiles(openCtx)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil { // closeFiles may already be through
		c.Close()
		return nil, errClosed
	}
	t.sftp = c
	go func() {
		_ = c.Wait()
		t.sftpMu.Lock()
		defer t.sftpMu.Unlock()
		if t.sftp == c {
			t.sftp = nil // lost, the next use opens a new one
		}
	}()
	return c, nil
}

func (t *webTerm) closeFiles() {
	t.transfers.stop()
	t.sftpMu.Lock()
	c := t.sftp
	t.sftp = nil
	t.sftpMu.Unlock()
	if c != nil {
		c.Close()
	}
}

func (s *Server) handlePrepareTransfer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Upload    bool
		Path      string // what to download, or the directory to upload to
		Name      string // upload only; may start with directories, which are created
		Overwrite bool
	}
	t := s.terminalPost(w, r, &in)
	if t == nil {
		return
	}
	if needed := map[bool]permission{false: filesRead, true: filesWrite}[in.Upload]; !t.sess.can(needed) {
		s.denyFile(w, t, map[bool]string{false: "download", true: "upload"}[in.Upload], path.Join(in.Path, in.Name), needed)
		return
	}
	tk := &ticket{term: t, upload: in.Upload, path: remotePath(in.Path), overwrite: in.Overwrite}
	var size int64
	err := t.withFiles(func(_ context.Context, c *sftp.Client) error {
		if in.Upload {
			for name := range strings.SplitSeq(in.Name, "/") {
				if !validFileName(name) {
					return errors.New("文件名无效")
				}
			}
			if st, err := c.Stat(tk.path); err != nil {
				return err
			} else if !st.IsDir() {
				return errors.New("上传位置不是目录")
			}
			tk.path = path.Join(tk.path, in.Name)
			if strings.Contains(in.Name, "/") {
				if err := c.MkdirAll(path.Dir(tk.path)); err != nil {
					return err
				}
			}
			return checkUpload(c, tk)
		}
		st, err := c.Stat(tk.path)
		if err != nil {
			return err
		}
		if tk.dir = st.IsDir(); tk.dir {
			_, err := c.ReadDir(tk.path)
			return err
		}
		f, n, err := openDownload(c, tk.path)
		if err != nil {
			return err
		}
		size = n
		return f.Close()
	})
	if err != nil {
		writeFileError(w, err)
		return
	}
	id := s.files.add(tk)
	if id == "" {
		http.Error(w, errClosed.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": id, "name": tk.saveAs(), "size": size})
}

// saveAs is the name of a download.
func (tk *ticket) saveAs() string {
	name := path.Base(tk.path)
	if !tk.dir {
		return name
	}
	if !validFileName(name) || name == "/" {
		name = "files"
	}
	return name + ".zip"
}

func validFileName(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\x00")
}

// terminalPost decodes a request about the files of a terminal. It returns nil
// after refusing one.
func (s *Server) terminalPost(w http.ResponseWriter, r *http.Request, in any) *webTerm {
	if !s.readPost(w, r, in) {
		return nil
	}
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	t := s.files.term(r.PathValue("id"), sess)
	if t == nil {
		http.Error(w, errClosed.Error(), http.StatusNotFound)
	}
	return t
}

// remotePath makes a user's path relative to where SFTP starts, the home
// directory.
func remotePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = strings.TrimLeft(p[1:], "/")
	}
	return path.Clean(p)
}

func openDownload(c *sftp.Client, p string) (*sftp.File, int64, error) {
	st, err := c.Stat(p) // before opening, which may block on a pipe
	switch {
	case err != nil:
		return nil, 0, err
	case !st.Mode().IsRegular():
		return nil, 0, errors.New("仅支持下载普通文件")
	}
	f, err := c.Open(p)
	return f, st.Size(), err
}

// checkUpload finds out what an upload to tk.path would run into.
func checkUpload(c *sftp.Client, tk *ticket) error {
	if _, _, err := uploadTarget(c, tk); err != nil {
		return err
	}
	f, tmp, err := createTemp(c, tk.path)
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), c.Remove(tmp))
}

// uploadTarget returns the file to write, following links, and what it
// replaces, if anything.
func uploadTarget(c *sftp.Client, tk *ticket) (string, fs.FileInfo, error) {
	p := tk.path
	for range 10 {
		st, err := c.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return p, nil, nil
		case err != nil:
			return "", nil, err
		case !tk.overwrite && !st.IsDir():
			return "", nil, errExists
		case st.Mode()&fs.ModeSymlink != 0:
			link, err := c.ReadLink(p)
			if err != nil {
				return "", nil, err
			}
			if !path.IsAbs(link) {
				link = path.Join(path.Dir(p), link)
			}
			p = link
		case !st.Mode().IsRegular():
			return "", nil, errors.New("已存在同名目录或特殊文件，无法覆盖")
		default:
			return p, st, nil
		}
	}
	return "", nil, errors.New("符号链接层数过多")
}

func createTemp(c *sftp.Client, target string) (*sftp.File, string, error) {
	tmp := path.Join(path.Dir(target), ".hopgate-"+newID()+".part")
	f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	return f, tmp, err
}

// upload writes to a temporary file first, so that a broken transfer neither
// leaves half a file behind nor destroys the old one.
func upload(c *sftp.Client, tk *ticket, r *body) error {
	target, _, err := uploadTarget(c, tk)
	if err != nil {
		return err
	}
	f, tmp, err := createTemp(c, target)
	if err != nil {
		return err
	}
	_, err = f.ReadFromWithConcurrency(r, 0)
	if e := r.err.Load(); err == nil && e != nil {
		err = *e // it takes an ErrUnexpectedEOF for the end of the file
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = replace(c, tk, tmp)
	}
	if err != nil {
		_ = c.Remove(tmp)
	}
	return err
}

func replace(c *sftp.Client, tk *ticket, tmp string) error {
	target, old, err := uploadTarget(c, tk) // may have changed meanwhile
	if err != nil {
		return err
	}
	if old == nil {
		return c.Rename(tmp, target)
	}
	if st, ok := old.Sys().(*sftp.FileStat); ok {
		_ = c.Chown(tmp, int(st.UID), int(st.GID)) // only root may give files away
	}
	if err := c.Chmod(tmp, old.Mode().Perm()); err != nil {
		return err
	}
	if _, ok := c.HasExtension("posix-rename@openssh.com"); ok {
		return c.PosixRename(tmp, target)
	}
	if err := c.Remove(target); err != nil {
		return err
	}
	return c.Rename(tmp, target)
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil || !s.sameOrigin(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tk := s.files.take(r.PathValue("ticket"), sess, true)
	if tk == nil {
		http.Error(w, errExpired.Error(), http.StatusNotFound)
		return
	}
	in := &body{r: r.Body}
	var gone bool
	err := tk.term.withFiles(func(ctx context.Context, c *sftp.Client) error {
		defer interrupt(ctx, w)()
		err := upload(c, tk, in)
		gone = ctx.Err() != nil
		return err
	})
	s.logTransfer(r, tk, in.n.Load(), err)
	if err != nil {
		if !gone {
			// Browsers only show the answer once they have sent everything.
			_, _ = io.Copy(io.Discard, r.Body)
		}
		writeFileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDownload is opened by the browser like any link, so that it saves the
// file by itself. Links cannot carry the console's token; the ticket stands in
// for it.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	sess := s.ready(s.cookieSession(r))
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tk := s.files.take(r.PathValue("ticket"), sess, false)
	if tk == nil {
		http.Error(w, errExpired.Error(), http.StatusNotFound)
		return
	}
	out := &limited{w: w, left: -1}
	err := tk.term.withFiles(func(ctx context.Context, c *sftp.Client) error {
		h := w.Header()
		if tk.dir {
			h.Set("Content-Type", "application/zip")
			h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": tk.saveAs()}))
			h.Set("Cache-Control", "no-store")
			defer interrupt(ctx, w)()
			out.started = true
			return writeZip(c, tk.path, out)
		}
		f, size, err := openDownload(c, tk.path)
		if err != nil {
			return err
		}
		defer f.Close()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": tk.saveAs()}))
		h.Set("Cache-Control", "no-store")
		// Files in /proc claim to be empty.
		if size > 0 {
			h.Set("Content-Length", strconv.FormatInt(size, 10))
			out.left = size
		}
		defer interrupt(ctx, w)()
		out.started = true
		if _, err = f.WriteTo(out); errors.Is(err, errFull) {
			err = nil // the file has grown
		}
		if err == nil && out.left > 0 {
			err = io.ErrUnexpectedEOF
		}
		return err
	})
	s.logTransfer(r, tk, out.n, err)
	if err != nil {
		if out.started {
			panic(http.ErrAbortHandler) // makes the browser report a failed download
		}
		http.Error(w, fileError(err), http.StatusBadRequest)
	}
}

func (s *Server) logTransfer(r *http.Request, tk *ticket, n int64, err error) {
	t := tk.term
	log := s.log.With("user", t.sess.user, "remote", clientIP(r), "cluster", t.cluster, "service", t.service,
		"upload", tk.upload, "path", tk.path, "bytes", n)
	if err != nil {
		log.Warn("file transfer failed", "err", err)
	} else {
		log.Info("file transferred")
	}
	action := "download"
	if tk.upload {
		action = "upload"
	}
	s.recordFile(t, fileAction{Action: action, Path: tk.path, Bytes: n, Failed: err != nil})
}

func (s *Server) denyFile(w http.ResponseWriter, t *webTerm, action, path string, needed permission) {
	t.audit(auditEvent{Action: auditFile + action, Detail: path, Result: errNo(needed).Error(), Failed: true})
	http.Error(w, errNo(needed).Error(), http.StatusForbidden)
}

func (s *Server) recordFile(t *webTerm, a fileAction) {
	a.Time = time.Now()
	e := auditEvent{Action: auditFile + a.Action, Detail: a.Path, Failed: a.Failed}
	switch {
	case a.Bytes > 0:
		e.Result = fmt.Sprintf("%d 字节", a.Bytes)
		if a.Failed {
			e.Result = "未完成，已传输 " + e.Result
		}
	case a.Failed:
		e.Result = "失败"
	}
	t.audit(e)
	if err := t.rec.file(a); err != nil {
		s.log.Error("cannot record file access", "err", err)
	}
}

// interrupt unblocks a request's reads and writes once ctx ends.
func interrupt(ctx context.Context, w http.ResponseWriter) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now())
		_ = rc.SetWriteDeadline(time.Now())
	})
}

// body counts what is read and keeps the error that ended it early. A failed
// transfer may still be reading in the background.
type body struct {
	r   io.Reader
	n   atomic.Int64
	err atomic.Pointer[error]
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n.Add(int64(n))
	if err != nil && err != io.EOF {
		b.err.Store(&err)
	}
	return n, err
}

var errFull = errors.New("complete")

// limited passes on at most left bytes, or everything if left is negative.
type limited struct {
	w       io.Writer
	left, n int64
	started bool
}

func (l *limited) Write(p []byte) (int, error) {
	full := l.left >= 0 && int64(len(p)) > l.left
	if full {
		p = p[:l.left]
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	if l.left >= 0 {
		l.left -= int64(n)
	}
	if err == nil && full {
		err = errFull
	}
	return n, err
}

func writeFileError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, errExists) {
		code = http.StatusConflict
	}
	http.Error(w, fileError(err), code)
}

// fileError words an error for the user.
func fileError(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "文件或目录不存在"
	case errors.Is(err, fs.ErrPermission):
		return "权限不足"
	case errors.As(err, new(*sftp.StatusError)):
		return "服务器执行操作失败：" + err.Error()
	}
	return err.Error()
}
