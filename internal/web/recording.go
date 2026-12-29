package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/itmisx/hopgate/internal/fsutil"
)

// recordings keeps what users saw in their terminals: <id>.cast holds the
// output in asciicast v2 format, <id>.json describes the session. Input is not
// stored, because it contains passwords.
type recordings struct {
	dir string
	log *slog.Logger

	keepDays int          // forever if not positive
	maxTotal int64        // bytes, unlimited if not positive
	maxOne   int64        // bytes of a single recording
	written  atomic.Int64 // since the last cleanUp because of maxTotal
	cleaning sync.Mutex

	mu   sync.Mutex
	live map[string]bool
}

const (
	recordingTime = "20060102-150405" // in UTC, at the start of an id
	maxRecording  = 500 << 20
)

// errRecordingFull ends a session, as nobody works unrecorded.
var errRecordingFull = errors.New("本次会话的录像已达到 500 MB 上限，会话已结束。如需继续操作，请重新连接")

type recordingInfo struct {
	ID      string     `json:"id"`
	User    string     `json:"user"`
	Account string     `json:"account,omitempty"` // see session; old recordings have none
	Cluster string     `json:"cluster"`
	Service string     `json:"service"`
	Type    string     `json:"type,omitempty"` // see serviceType; old recordings have none
	Remote  string     `json:"remote"`
	Start   time.Time  `json:"start"`
	End     *time.Time `json:"end,omitempty"` // missing while live or after a crash
	Live    bool       `json:"live"`
	// FilesOnly: there was no terminal, so there is nothing to replay.
	FilesOnly bool `json:"filesOnly,omitempty"`

	// What was done to files outside the shell. Their contents are not kept.
	Files []fileAction `json:"files,omitempty"`
}

type fileAction struct {
	Action string    `json:"action"` // upload, download, mkdir, delete
	Path   string    `json:"path"`
	Bytes  int64     `json:"bytes"` // transferred, even if it failed
	Time   time.Time `json:"time"`
	Failed bool      `json:"failed"`
}

var recordingID = regexp.MustCompile(`^\d{8}-\d{6}-[A-Z2-7]{26}$`)

func openRecordings(dataDir string, keepDays, maxGB int, log *slog.Logger) (*recordings, error) {
	r := &recordings{
		dir: filepath.Join(dataDir, "recordings"), log: log, live: map[string]bool{},
		keepDays: keepDays, maxTotal: int64(maxGB) << 30, maxOne: maxRecording,
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *recordings) path(id, ext string) string { return filepath.Join(r.dir, id+ext) }

func (r *recordings) isLive(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live[id]
}

// get describes one recording, or returns nil.
func (r *recordings) get(id string) *recordingInfo {
	if !recordingID.MatchString(id) {
		return nil
	}
	var info recordingInfo
	b, err := os.ReadFile(r.path(id, ".json"))
	if err != nil || json.Unmarshal(b, &info) != nil {
		return nil
	}
	info.ID, info.Live = id, r.isLive(id)
	return &info
}

// mayWatch tells whether a recording is the user's own, or the user may see
// all of them.
func (s *session) mayWatch(i recordingInfo) bool {
	return s.can(recordingsView) || i.Account != "" && i.Account == s.account
}

func (r *recordings) list() ([]recordingInfo, error) {
	files, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, err
	}
	out := []recordingInfo{}
	for _, f := range slices.Backward(files) { // names start with the time
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || !recordingID.MatchString(id) {
			continue
		}
		b, err := os.ReadFile(r.path(id, ".json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var info recordingInfo
		if err == nil {
			err = json.Unmarshal(b, &info)
		}
		if err != nil {
			r.log.Warn("unreadable recording", "id", id, "err", err)
			continue
		}
		info.ID, info.Live = id, r.isLive(id)
		out = append(out, info)
	}
	return out, nil
}

// cleanUp removes recordings that are too old and, if they still take too much
// room, the oldest of the others. It goes by the names of the files, so that it
// also gets those that a crash has left incomplete.
func (r *recordings) cleanUp() {
	r.cleaning.Lock()
	defer r.cleaning.Unlock()
	if fsutil.Allowed() != nil {
		return
	}
	files, err := os.ReadDir(r.dir)
	if err != nil {
		r.log.Warn("cannot clean up recordings", "err", err)
		return
	}
	type recording struct {
		id    string
		files []string
		size  int64
	}
	var all []*recording // the oldest first, as names start with the time
	var total int64
	for _, f := range files {
		id, _, _ := strings.Cut(f.Name(), ".")
		if !recordingID.MatchString(id) {
			continue
		}
		if len(all) == 0 || all[len(all)-1].id != id {
			all = append(all, &recording{id: id})
		}
		rec := all[len(all)-1]
		rec.files = append(rec.files, f.Name())
		if fi, err := f.Info(); err == nil {
			rec.size += fi.Size()
			total += fi.Size()
		}
	}
	first := time.Now().AddDate(0, 0, -r.keepDays).UTC().Format(recordingTime)
	excess := 0
	for _, rec := range all {
		old := r.keepDays > 0 && rec.id < first
		if !old && (r.maxTotal <= 0 || total <= r.maxTotal-r.step()) {
			break
		}
		if r.isLive(rec.id) {
			continue
		}
		for _, name := range rec.files {
			if err := os.Remove(filepath.Join(r.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.log.Warn("cannot remove recording", "err", err)
			}
		}
		total -= rec.size
		if !old {
			excess++
		}
	}
	if excess > 0 {
		r.log.Warn("removed recordings before their time, because http.recording_gb is reached", "count", excess)
	}
}

// step is how much is written before the room taken is looked at again. So much
// is kept free, in order not to exceed the limit in between.
func (r *recordings) step() int64 { return min(r.maxTotal/20, 64<<20) }

// wrote is told about everything that is added to recordings.
func (r *recordings) wrote(n int) {
	if r.maxTotal > 0 && r.written.Add(int64(n)) >= r.step() {
		r.written.Store(0)
		go r.cleanUp()
	}
}

type recorder struct {
	store *recordings
	info  recordingInfo

	mu   sync.Mutex
	f    *os.File
	size int64
	full bool   // maxOne is reached
	tail []byte // start of a character whose remaining bytes haven't come yet
}

func (r *recordings) start(info recordingInfo, cols, rows int) (*recorder, error) {
	info.Start = time.Now()
	info.ID = info.Start.UTC().Format(recordingTime) + "-" + newID()
	r.setLive(info.ID, true) // before there is anything to clean up
	f, err := os.OpenFile(r.path(info.ID, ".cast"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		r.setLive(info.ID, false)
		return nil, err
	}
	rec := &recorder{store: r, info: info, f: f}
	err = json.NewEncoder(f).Encode(map[string]any{
		"version": 2, "width": cols, "height": rows, "timestamp": info.Start.Unix(),
		"title": info.User + " @ " + info.Cluster + "/" + info.Service,
	})
	if err == nil {
		err = rec.saveInfo()
	}
	if err != nil {
		f.Close()
		r.setLive(info.ID, false)
		return nil, err
	}
	return rec, nil
}

func (r *recordings) setLive(id string, live bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if live {
		r.live[id] = true
	} else {
		delete(r.live, id)
	}
}

func (r *recorder) saveInfo() error {
	b, err := json.Marshal(r.info)
	if err != nil {
		return err
	}
	return fsutil.ReplacePrivate(r.store.path(r.info.ID, ".json"), b)
}

func (r *recorder) event(typ, data string) error {
	b, err := json.Marshal([]any{time.Since(r.info.Start).Seconds(), typ, data})
	if err != nil {
		return err
	}
	n := len(b) + 1
	if r.full = r.full || r.size+int64(n) > r.store.maxOne; r.full {
		return errRecordingFull
	}
	r.size += int64(n)
	r.store.wrote(n)
	_, err = r.f.Write(append(b, '\n'))
	return err
}

func (r *recorder) output(p []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := append(r.tail, p...)
	n := len(b)
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if c := b[len(b)-i]; utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				n = len(b) - i
			}
			break
		}
	}
	r.tail = slices.Clone(b[n:])
	if n == 0 {
		return nil
	}
	return r.event("o", string(b[:n]))
}

func (r *recorder) resize(cols, rows int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.event("r", fmt.Sprintf("%dx%d", cols, rows))
}

func (r *recorder) file(a fileAction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.info.Files = append(r.info.Files, a)
	return r.saveInfo()
}

func (r *recorder) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.info.End = &now
	if err := errors.Join(r.f.Close(), r.saveInfo()); err != nil {
		r.store.log.Error("cannot finish recording", "err", err)
	}
	r.store.setLive(r.info.ID, false)
}

func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	list, err := s.recordings.list()
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, slices.DeleteFunc(list, func(i recordingInfo) bool { return !sess.mayWatch(i) }))
}

// recording returns the one that a request is about, if the user may watch it,
// and answers the request otherwise.
func (s *Server) recording(w http.ResponseWriter, r *http.Request) *recordingInfo {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	info := s.recordings.get(r.PathValue("id"))
	if info == nil || !sess.mayWatch(*info) {
		http.NotFound(w, r)
		return nil
	}
	return info
}

func (s *Server) handleRecordingInfo(w http.ResponseWriter, r *http.Request) {
	if info := s.recording(w, r); info != nil {
		writeJSON(w, http.StatusOK, info)
	}
}

func (s *Server) handleRecording(w http.ResponseWriter, r *http.Request) {
	info := s.recording(w, r)
	if info == nil {
		return
	}
	w.Header().Set("Content-Type", "application/x-asciicast")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, s.recordings.path(info.ID, ".cast"))
}
