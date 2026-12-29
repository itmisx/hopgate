package web

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/itmisx/hopgate/internal/fsutil"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// Actions of audit events. What comes before the dot is their kind. The console
// shows the kinds terminal, sql, k8s and web as one, "use".
const (
	auditLogin       = "login.ok"
	auditLoginFailed = "login.failed"
	auditLogout      = "login.logout"

	auditDenied = "login.denied" // a service that is not for this user

	auditTerminal = "terminal.open"
	auditBlocked  = "terminal.blocked" // a command that the user must not run
	auditSQLOpen  = "sql.open"
	auditSQL      = "sql.run"
	auditSQLUse   = "sql.database"
	auditK8sOpen  = "k8s.open"
	auditK8s      = "k8s.request"
	auditWeb      = "web.request"
	auditFile     = "file." // and what was done, see fileAction
	auditFileOpen = "file.open"

	auditPassword = "config.password"
	auditTOTPOn   = "config.totp_on"
	auditTOTPOff  = "config.totp_off"

	auditServiceAdd    = "config.service_add"
	auditServiceEdit   = "config.service_edit"
	auditServiceRemove = "config.service_remove"
	auditHostKey       = "config.host_key"
	auditJoinToken     = "config.join_token"
	auditJoin          = "config.join"
	auditLinkOn        = "config.link_on"
	auditLinkOff       = "config.link_off"
	auditLinkRemove    = "config.link_remove"
	auditManageOn      = "config.manage_on"
	auditManageOff     = "config.manage_off"

	auditOIDC         = "config.oidc"
	auditUserAdd      = "config.user_add"
	auditUserEdit     = "config.user_edit"
	auditUserOn       = "config.user_on"
	auditUserOff      = "config.user_off"
	auditUserRemove   = "config.user_remove"
	auditUserPassword = "config.user_password"
	auditUserTOTP     = "config.user_totp"
	auditRoleAdd      = "config.role_add"
	auditRoleEdit     = "config.role_edit"
	auditRoleRemove   = "config.role_remove"
	auditExport       = "config.export"
	auditImport       = "config.import"
)

const (
	// auditRepeat is for how long doing the same again is not worth another
	// event. Many pages send a request every few seconds.
	auditRepeat = 5 * time.Minute
	// maxNoted is how many things are remembered for that, per login.
	maxNoted = 5000
	// maxAuditText limits what is kept of a statement. The recording has all.
	maxAuditText = 16 << 10
)

type auditEvent struct {
	Time    time.Time `json:"time"`
	User    string    `json:"user,omitempty"`
	Account string    `json:"account,omitempty"` // see session
	Remote  string    `json:"remote"`
	Action  string    `json:"action"`
	Cluster string    `json:"cluster,omitempty"`
	Service string    `json:"service,omitempty"`
	Type    string    `json:"type,omitempty"` // of the service, see serviceType
	Detail  string    `json:"detail,omitempty"`
	Result  string    `json:"result,omitempty"`
	Failed  bool      `json:"failed,omitempty"`
	// Recording is the id of the session's recording.
	Recording string `json:"recording,omitempty"`
	// FilesOnly is like that of the recording.
	FilesOnly bool `json:"filesOnly,omitempty"`
}

// auditLog keeps events in a file for each day, one JSON object per line.
// What happens on the screen of a terminal is in the recordings only.
type auditLog struct {
	dir      string
	keepDays int
	log      *slog.Logger
	failures *rate.Limiter // so that nobody can fill the disk without logging in

	mu  sync.Mutex
	day string // of the last event

	index auditIndex
}

const auditDay = "2006-01-02"

// openAudit keeps the index in indexDir, or with the files if that is empty.
func openAudit(dataDir, indexDir string, keepDays int, log *slog.Logger) (*auditLog, error) {
	a := &auditLog{dir: filepath.Join(dataDir, "audit"), keepDays: keepDays, log: log, failures: rate.NewLimiter(1, 100)}
	a.index = auditIndex{log: a, path: filepath.Join(cmp.Or(indexDir, a.dir), "index.db")}
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return nil, err
	}
	if days, err := a.days(); err == nil && len(days) > 0 {
		go a.updateIndex()
	}
	return a, nil
}

// updateIndex does ahead of time what the next search would have to wait for.
func (a *auditLog) updateIndex() {
	if err := a.index.use(func(*sql.DB) error { return nil }); err != nil {
		a.log.Warn("cannot update the index of the audit log", "err", err)
	}
}

// add stores an event. Failing to do so doesn't stop what the user does, or a
// full disk would lock out the administrator.
func (a *auditLog) add(e auditEvent) {
	e.Time = time.Now()
	e.Detail, e.Result = clip(e.Detail), clip(e.Result)
	b, err := json.Marshal(e)
	if err != nil {
		a.log.Error("cannot write audit log", "err", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	day := e.Time.Format(auditDay)
	if day != a.day {
		if a.day != "" {
			go a.updateIndex()
		}
		a.day = day
	}
	var f *os.File
	if err = fsutil.Allowed(); err == nil {
		f, err = os.OpenFile(a.file(day), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	}
	if err == nil {
		_, err = f.Write(append(b, '\n'))
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		a.log.Error("cannot write audit log", "err", err)
	}
}

func clip(s string) string {
	if len(s) <= maxAuditText {
		return s
	}
	return strings.ToValidUTF8(s[:maxAuditText], "") + "…（内容过长，完整内容见会话录像）"
}

// days returns the days there are events of, the latest first.
func (a *auditLog) days() ([]string, error) {
	files, err := os.ReadDir(a.dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range slices.Backward(files) {
		day, ok := strings.CutSuffix(f.Name(), ".jsonl")
		if _, err := time.Parse(auditDay, day); ok && err == nil {
			out = append(out, day)
		}
	}
	return out, nil
}

// cleanUp removes events that are too old.
func (a *auditLog) cleanUp() {
	if a.keepDays <= 0 || fsutil.Allowed() != nil {
		return
	}
	days, err := a.days()
	first := time.Now().AddDate(0, 0, -a.keepDays).Format(auditDay)
	removed := false
	for _, d := range days {
		if d < first {
			err = errors.Join(err, os.Remove(a.file(d)))
			removed = true
		}
	}
	if err != nil {
		a.log.Warn("cannot clean up audit log", "err", err)
	}
	if removed {
		a.updateIndex() // it has the old events, too
	}
}

const (
	maxAuditPage = 200
	// maxAuditCount is up to where matching events are counted, as counting all
	// of a large log takes long.
	maxAuditCount = 10000
)

// auditSearch describes events to look for. All but max may be missing.
type auditSearch struct {
	before   int64     // the id of an event, see eventID
	from, to time.Time // to is exclusive
	user     string
	kind     string // see auditEvent.kind
	typ      string
	text     string
	max      int
}

// find returns the latest events that match. next is where to continue, if
// there is more.
func (a *auditLog) find(q auditSearch) (out []auditEvent, next int64, err error) {
	ids, err := a.index.find(q)
	if err != nil {
		return nil, 0, err
	}
	if len(ids) > q.max {
		ids = ids[:q.max]
		next = ids[q.max-1]
	}
	out, err = a.read(ids)
	return out, next, err
}

func (s *Server) handleAuditUsers(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, auditView) == nil {
		return
	}
	names, err := s.audit.index.userNames()
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, names)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, auditView) == nil {
		return
	}
	q := r.URL.Query()
	search := auditSearch{max: maxAuditPage, user: q.Get("user"), kind: q.Get("kind"), typ: q.Get("type"), text: strings.TrimSpace(q.Get("q"))}
	for name, t := range map[string]*time.Time{"from": &search.from, "to": &search.to} {
		if v := q.Get(name); v != "" {
			var err error
			if *t, err = time.Parse(time.RFC3339, v); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		}
	}
	if v := q.Get("before"); v != "" {
		var err error
		if search.before, err = strconv.ParseInt(v, 10, 64); err != nil || search.before <= 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		var err error
		if search.max, err = strconv.Atoi(v); err != nil || search.max < 1 || search.max > maxAuditPage {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
	}
	list, next, err := s.audit.find(search)
	total := len(list)
	if err == nil && search.before == 0 && next > 0 {
		total, err = s.audit.index.count(search, maxAuditCount+1)
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	page := struct {
		Events []auditEvent `json:"events"`
		Next   string       `json:"next"` // a number too large for JavaScript
		// Only on the first page. More means that there are more than Total.
		Total *int `json:"total,omitempty"`
		More  bool `json:"more,omitempty"`
	}{Events: list}
	if search.before == 0 {
		page.More = total > maxAuditCount
		total = min(total, maxAuditCount)
		page.Total = &total
	}
	if next > 0 {
		page.Next = strconv.FormatInt(next, 10)
	}
	writeJSON(w, http.StatusOK, page)
}

// note adds an event of a logged in user.
func (s *Server) note(r *http.Request, sess *session, e auditEvent) {
	e.User, e.Account, e.Remote = sess.user, sess.account, clientIP(r)
	s.audit.add(e)
}

// noteOnce adds an event unless the same was noted a moment ago.
func (s *Server) noteOnce(r *http.Request, sess *session, e auditEvent) {
	key := strings.Join([]string{e.Action, e.Cluster, e.Service, e.Detail}, "\n")
	now := time.Now()
	s.auth.mu.Lock()
	last, seen := sess.noted[key]
	seen = seen && now.Sub(last) < auditRepeat
	if !seen {
		if len(sess.noted) >= maxNoted {
			maps.DeleteFunc(sess.noted, func(_ string, t time.Time) bool { return now.Sub(t) >= auditRepeat })
		}
		if sess.noted == nil || len(sess.noted) >= maxNoted {
			sess.noted = map[string]time.Time{}
		}
		sess.noted[key] = now
	}
	s.auth.mu.Unlock()
	if !seen {
		s.note(r, sess, e)
	}
}

func (s *Server) noteDenied(r *http.Request, sess *session, clusterName, name string) {
	s.noteOnce(r, sess, auditEvent{Action: auditDenied, Cluster: clusterName, Service: name, Type: serviceType(s.cluster.Service(clusterName, name)), Failed: true})
}

// serviceType is a service's type as administrators search for it. Terminals of
// a cluster's own machine and SSH are the same, because other clusters cannot
// tell them apart.
func serviceType(svc *pb.Service) string {
	switch svc.GetType() {
	case pb.ServiceType_SERVICE_TYPE_WEB:
		return "web"
	case pb.ServiceType_SERVICE_TYPE_SSH, pb.ServiceType_SERVICE_TYPE_TERMINAL:
		return "terminal"
	case pb.ServiceType_SERVICE_TYPE_MYSQL:
		return "mysql"
	case pb.ServiceType_SERVICE_TYPE_POSTGRES:
		return "postgres"
	case pb.ServiceType_SERVICE_TYPE_K8S:
		return "k8s"
	}
	return ""
}

// noteWeb adds what a user does with a web service: the pages they open and
// everything that may change something, but not what pages load by themselves.
// The query is left out, because it often contains secrets.
func (s *Server) noteWeb(r *http.Request, sess *session, clusterName, name string, status int) {
	what := r.Method
	switch {
	case r.Header.Get("Upgrade") != "":
		what = "WebSocket"
	case isNavigation(r):
	case r.Method == http.MethodGet, r.Method == http.MethodHead, r.Method == http.MethodOptions:
		return
	}
	e := auditEvent{Action: auditWeb, Cluster: clusterName, Service: name, Type: "web", Detail: what + " " + r.URL.EscapedPath(), Failed: status == 0 || status >= 400}
	if e.Result = strconv.Itoa(status); status == 0 {
		e.Result = "无响应"
	}
	s.noteOnce(r, sess, e)
}
