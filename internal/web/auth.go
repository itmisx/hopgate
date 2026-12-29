package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/time/rate"

	"github.com/itmisx/hopgate/internal/store"
)

const (
	// A session ends after this time without the user doing anything, and after
	// sessionMax in any case. With single sign-on that is oidcMax, as only a new
	// login shows which roles the provider still gives.
	sessionTTL = 12 * time.Hour
	sessionMax = 7 * 24 * time.Hour
	oidcMax    = 12 * time.Hour
	ticketTTL  = 30 * time.Second

	methodPassword = "password"
	methodOIDC     = "oidc"
)

// session is a login. Where web services have their own subdomains, each of
// those gets a grant instead, usable for that host only.
type session struct {
	user, method string
	// account is the id of the user, see users. Roles are those given in the
	// console and by the role mapping of single sign-on. Whatever changes them
	// ends the session.
	account string
	roles   []string
	token   string // see Server.anySession
	admin   bool   // may do everything
	// permissions are what the user may do with the services meant for them.
	permissions []permission
	askChange   bool   // asked to replace an initial password, not answered yet; guarded by auth.mu
	totpSecret  string // proposed, not active yet; guarded by auth.mu
	// credential is what the login was based on, see Server.credential.
	credential string // guarded by auth.mu

	noted map[string]time.Time // see noteOnce; guarded by auth.mu
	trail trail

	auth    *auth
	expires time.Time // guarded by auth.mu
	end     time.Time // expires cannot be put off any further
	timer   *time.Timer
	ctx     context.Context // cancelled on logout and expiry, ends live connections
	cancel  context.CancelFunc
}

type grant struct {
	sess *session
	host string // origin host this grant is valid for
	// Tickets are the one-time form passed through the URL.
	expires time.Time
}

type auth struct {
	ttl, max time.Duration
	log      *slog.Logger
	db       *store.Store
	saver    *store.Writer // keeps sessions over a restart, see save; may be nil
	mu       sync.Mutex
	saved    time.Time
	sessions map[string]*session // by sessionKey
	grants   map[string]grant
	tickets  map[string]grant
	limits   map[string]*rate.Limiter
	// known are the addresses that users have logged in from, see allowName.
	known map[string]time.Time
}

func newAuth() *auth {
	return &auth{
		ttl: sessionTTL, max: sessionMax,
		sessions: map[string]*session{}, grants: map[string]grant{},
		tickets: map[string]grant{}, limits: map[string]*rate.Limiter{},
		known: map[string]time.Time{},
	}
}

// allow limits login attempts per client address.
func (a *auth) allow(r *http.Request) bool {
	return a.limit("from "+network(r), 6*time.Second, 20)
}

// allowName limits attempts to log in as somebody, from whatever address. So
// that this locks out nobody, it does not apply where they logged in before.
func (a *auth) allowName(r *http.Request, name string) bool {
	a.mu.Lock()
	at, ok := a.known[knownKey(r, name)]
	a.mu.Unlock()
	if ok && time.Since(at) < knownTime {
		return true
	}
	return a.limit("as "+limitName(name), 30*time.Second, 30)
}

// allowConfirm limits how often a user can enter the password again, from
// whatever address.
func (a *auth) allowConfirm(r *http.Request, account string) bool {
	return a.allow(r) && a.limit("again "+account, 30*time.Second, 30)
}

const (
	knownTime = 30 * 24 * time.Hour
	maxKnown  = 10000
)

// remember notes from where somebody has logged in.
func (a *auth) remember(r *http.Request, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.known) >= maxKnown {
		maps.DeleteFunc(a.known, func(_ string, at time.Time) bool { return time.Since(at) >= knownTime })
	}
	if len(a.known) >= maxKnown {
		clear(a.known)
	}
	a.known[knownKey(r, name)] = time.Now()
}

func knownKey(r *http.Request, name string) string { return network(r) + " " + limitName(name) }

// limitName is the same for all ways to write a name.
func limitName(name string) string {
	// The same letters are equal as in strings.EqualFold.
	return digest(strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, name))
}

// network is what a client can hardly change: its address, or for IPv6 the
// network, as it has all addresses in there.
func network(r *http.Request) string {
	ip, err := netip.ParseAddr(clientIP(r))
	if err != nil {
		return clientIP(r)
	}
	if ip = ip.Unmap().WithZone(""); ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}

func (a *auth) limit(key string, every time.Duration, burst int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.limits) > 10000 {
		for k, l := range a.limits {
			if l.Tokens() >= float64(l.Burst()) {
				delete(a.limits, k)
			}
		}
	}
	l := a.limits[key]
	if l == nil {
		l = rate.NewLimiter(rate.Every(every), burst)
		a.limits[key] = l
	}
	return l.Allow()
}

// longest is how long a login lasts at most.
func (a *auth) longest(s *session) time.Duration {
	if s.method == methodOIDC {
		return min(a.max, oidcMax)
	}
	return a.max
}

func newID() string { return rand.Text() }

// add starts a session and returns its id.
func (a *auth) add(s *session) string {
	id := newID()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.purge()
	now := time.Now()
	s.token, s.expires, s.end = consoleToken(id), now.Add(a.ttl), now.Add(a.longest(s))
	if s.expires.After(s.end) {
		s.expires = s.end
	}
	a.start(sessionKey(id), s)
	a.save()
	return id
}

func (a *auth) start(key string, s *session) {
	s.auth = a
	ctx, cancel := context.WithCancel(context.Background())
	s.timer = time.AfterFunc(time.Until(s.expires), func() { a.expire(key, s) })
	s.ctx, s.cancel = ctx, func() { cancel(); s.timer.Stop() }
	a.sessions[key] = s
}

// sessionKey is what we remember of a session's id, so that nobody can log in
// with what is in the database.
func sessionKey(id string) string { return digest("session", id) }

// consoleToken is known to whoever knows the id, and does not reveal it.
func consoleToken(id string) string { return digest("console", id) }

func digest(parts ...string) string {
	b := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(b[:])
}

// savedSession leaves out what the user may do, which is looked up again.
type savedSession struct {
	Account    string    `json:"account"`
	Token      string    `json:"token"`
	Credential string    `json:"credential"`
	AskChange  bool      `json:"ask_change,omitempty"`
	Expires    time.Time `json:"expires"`
	End        time.Time `json:"end"`
}

// save lets users stay logged in when the program is started again or a
// standby takes over. It needs a.mu to be held.
func (a *auth) save() {
	if a.saver == nil {
		return
	}
	a.saved = time.Now()
	all := map[string]savedSession{}
	for key, s := range a.sessions {
		if s.valid() {
			all[key] = savedSession{s.account, s.token, s.credential, s.askChange, s.expires, s.end}
		}
	}
	b, err := json.Marshal(all)
	if err != nil {
		a.log.Error("cannot save the logins", "err", err)
		return
	}
	a.saver.Put(b)
}

// keepIn makes sessions outlast a restart.
func (a *auth) keepIn(db *store.Store, log *slog.Logger) {
	a.db, a.log, a.saver = db, log, db.Writer(store.Sessions, log)
}

// restore continues saved sessions for which login returns one.
func (a *auth) restore(login func(savedSession) *session) error {
	b, err := a.db.Get(store.Sessions)
	if b == nil || err != nil {
		return err
	}
	var all map[string]savedSession
	if err := json.Unmarshal(b, &all); err != nil {
		a.log.Warn("cannot read the saved logins", "err", err) // users have to log in again
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for key, old := range all {
		if !now.Before(old.Expires) || !now.Before(old.End) || old.Token == "" {
			continue
		}
		if s := login(old); s != nil && !old.End.After(now.Add(a.longest(s))) {
			s.token, s.credential, s.askChange, s.expires, s.end = old.Token, old.Credential, old.AskChange, old.Expires, old.End
			a.start(key, s)
		}
	}
	return nil
}

// credentialChanged is for users who have changed their own.
func (a *auth) credentialChanged(s *session, credential string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s.credential = credential
	a.save()
}

// expire ends a session, unless it was used in the meantime.
func (a *auth) expire(key string, s *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessions[key] != s {
		return
	}
	if left := time.Until(s.expires); left > 0 {
		s.timer.Reset(left)
		return
	}
	s.cancel()
	delete(a.sessions, key)
}

// touch notes that the user is active. What pages do by themselves, like
// refreshing a list, doesn't count.
func (s *session) touch() {
	if s == nil || s.auth == nil {
		return
	}
	s.auth.mu.Lock()
	defer s.auth.mu.Unlock()
	if s.expires = time.Now().Add(s.auth.ttl); s.expires.After(s.end) {
		s.expires = s.end
	}
	if time.Since(s.auth.saved) > time.Minute {
		s.auth.save()
	}
}

// left tells how long the session lasts and whether touch can prolong it.
func (s *session) left() (left time.Duration, more bool) {
	s.auth.mu.Lock()
	defer s.auth.mu.Unlock()
	return time.Until(s.expires), s.expires.Before(s.end)
}

// age is how long ago the login was.
func (a *auth) age(s *session) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Since(s.end.Add(-a.longest(s)))
}

func (a *auth) askChange(s *session) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return s.askChange
}

// skipChange keeps the initial password for this session.
func (a *auth) skipChange(s *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s.askChange = false
	a.save()
}

// passwordChanged ends all other sessions of the same user.
func (a *auth) passwordChanged(current *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	current.askChange = false
	a.endUser(current.account, current)
}

// userChanged ends all sessions of a user.
func (a *auth) userChanged(account string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.endUser(account, nil)
}

// endOutdated ends the sessions of a user that allow something else than the one
// about to start, because the roles at the provider have changed.
func (a *auth) endOutdated(now *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, s := range a.sessions {
		if s.account == now.account && (s.admin != now.admin || !slices.Equal(s.roles, now.roles) || !slices.Equal(s.permissions, now.permissions)) {
			s.cancel()
			delete(a.sessions, key)
		}
	}
}

// endReplaced ends the logins with a password that is no longer valid. current
// returns what the credential of a user is by now.
func (a *auth) endReplaced(current func(account string) string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ended := false
	for key, s := range a.sessions {
		if s.method == methodPassword && s.credential != current(s.account) {
			s.cancel()
			delete(a.sessions, key)
			ended = true
		}
	}
	if ended {
		a.save()
	}
}

// any tells whether somebody is logged in.
func (a *auth) any() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.sessions) > 0
}

// endOIDC ends the sessions of all users of single sign-on.
func (a *auth) endOIDC() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, s := range a.sessions {
		if s.method == methodOIDC {
			s.cancel()
			delete(a.sessions, key)
		}
	}
	a.save()
}

func (a *auth) endUser(account string, but *session) {
	for key, s := range a.sessions {
		if s != but && s.account == account {
			s.cancel()
			delete(a.sessions, key)
		}
	}
	a.save()
}

// pendingTOTP stores a proposed secret if one is given and returns the current.
func (a *auth) pendingTOTP(s *session, secret string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if secret != "" {
		s.totpSecret = secret
	}
	return s.totpSecret
}

func (a *auth) purge() {
	now := time.Now()
	for k, g := range a.grants {
		if !g.sess.valid() {
			delete(a.grants, k)
		}
	}
	for k, t := range a.tickets {
		if now.After(t.expires) {
			delete(a.tickets, k)
		}
	}
}

func (s *session) valid() bool { return s.ctx.Err() == nil && time.Now().Before(s.expires) }

func (a *auth) session(id string) *session {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[sessionKey(id)]; s != nil && s.valid() {
		return s
	}
	return nil
}

func (a *auth) logout(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := sessionKey(id)
	if s := a.sessions[key]; s != nil {
		s.cancel()
		delete(a.sessions, key)
		a.save()
		a.purge()
	}
}

func (a *auth) newTicket(s *session, host string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.purge()
	id := rand.Text()
	a.tickets[id] = grant{sess: s, host: host, expires: time.Now().Add(ticketTTL)}
	return id
}

// redeem turns a ticket into a grant id for the same host.
func (a *auth) redeem(ticket, host string) (id string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tickets[ticket]
	delete(a.tickets, ticket)
	if !ok || t.host != host || time.Now().After(t.expires) || !t.sess.valid() {
		return "", false
	}
	id = rand.Text()
	a.grants[id] = t
	return id, true
}

func (a *auth) granted(id, host string) *session {
	a.mu.Lock()
	defer a.mu.Unlock()
	if g, ok := a.grants[id]; ok && g.host == host && g.sess.valid() {
		return g.sess
	}
	return nil
}
