// Package cluster links clusters over gRPC and lets each reach the services of
// those that connect to it.
package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/user"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/certs"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/database"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/kube"
	"github.com/itmisx/hopgate/internal/store"
	"github.com/itmisx/hopgate/internal/terminal"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

const (
	dialTimeout     = 10 * time.Second
	openTimeout     = 15 * time.Second // covers the peer's dialTimeout
	registerTimeout = 10 * time.Second
	maxServices     = 1000
)

// AdminRole is the role of administrators in every cluster. Single sign-on
// cannot give it to anybody.
const AdminRole = "admin"

// Metadata keys.
const (
	metaCluster = "hopgate-cluster"
	metaAuth    = "authorization"
	metaConnID  = "hopgate-conn-id"
)

type Cluster struct {
	cfg      *config.Config
	log      *slog.Logger
	hostKeys func() (*hostkeys.Store, error)
	db       *store.Store

	tls         *tls.Config // for links from others, if we accept any
	fingerprint string      // see Fingerprint

	mu       sync.Mutex
	state    state               // what was set up at runtime, see manage.go
	services map[string]*service // from the config file and state
	links    map[linkKey]*link
	dialers  map[string]*dialer   // by peer name, unless disabled
	tokens   map[string]time.Time // hashes of join tokens and when they expire
	runCtx   context.Context      // set by Run

	onManaged func(peer string, ch ServiceChange, done Done)
}

// service is a service of this cluster.
type service struct {
	config.Service
	kube   func() (*kube.Config, http.Handler, error) // k8s only
	ctx    context.Context                            // ends connections once the service is changed or removed
	cancel context.CancelFunc
	used   map[Actor]time.Time // see logUse; guarded by Cluster.mu
}

// dialer keeps up the link to a cluster we connect to.
type dialer struct {
	cancel context.CancelFunc
	err    string // why there is no link; guarded by Cluster.mu
}

// Two clusters may be configured to dial each other, so a peer can have one link
// per direction. A new link only replaces an old one of the same direction.
type linkKey struct {
	peer    string
	inbound bool
}

// link is an established connection to a peer.
type link struct {
	peer    atomic.Pointer[pb.Register] // what it told about itself last; must not be modified
	since   time.Time
	cancel  context.CancelFunc // ends the link
	open    opener             // inbound only, like manage
	manage  manager
	changed chan struct{} // outbound only: our services have to be announced again
}

// opener connects to a service of the peer.
type opener func(ctx context.Context, service string, o options) (net.Conn, error)

type options struct {
	files bool         // the files behind a terminal instead of the terminal
	deny  access.Level // what must not be done with a database
}

// manager asks the peer to change one of its services.
type manager func(ctx context.Context, r *pb.ManageRequest) (*pb.ManageReply, error)

func newLink(cancel context.CancelFunc, open opener) *link {
	return &link{since: time.Now(), cancel: cancel, open: open, changed: make(chan struct{}, 1)}
}

func (l *link) announce() {
	select {
	case l.changed <- struct{}{}:
	default: // already pending
	}
}

func New(cfg *config.Config, db *store.Store, log *slog.Logger) (*Cluster, error) {
	c := &Cluster{
		cfg: cfg, log: log, db: db,
		services: map[string]*service{}, links: map[linkKey]*link{},
		dialers: map[string]*dialer{}, tokens: map[string]time.Time{},
	}
	c.hostKeys = sync.OnceValues(func() (*hostkeys.Store, error) {
		return hostkeys.Load(db, store.ManagedHostKeys)
	})
	if cfg.Listen != nil {
		var err error
		if c.tls, c.fingerprint, err = certs.SelfSigned(db, cfg.Name); err != nil {
			return nil, err
		}
	}
	for _, s := range cfg.Services {
		c.setService(s)
	}
	if err := c.loadState(); err != nil {
		return nil, err
	}
	return c, nil
}

// PeerToken is what the given peer from the config file has to use as its token
// for connecting to the cluster with this configuration.
func PeerToken(cfg *config.Config, db *store.Store, name string) (string, error) {
	for _, p := range cfg.Peers {
		if p.Name == name {
			_, fingerprint, err := certs.SelfSigned(db, cfg.Name)
			return config.JoinToken(p.Token, fingerprint), err
		}
	}
	return "", fmt.Errorf("%q is not listed in peers", name)
}

// Name is what this cluster calls itself.
func (c *Cluster) Name() string { return c.cfg.Name }

// setService makes a service available, replacing one of the same name.
func (c *Cluster) setService(s config.Service) {
	if s.Type == config.TypeShell && os.Geteuid() == 0 {
		c.log.Warn("running as root: users of this shell service get root access", "service", s.Name)
	}
	c.dropService(s.Name)
	c.services[s.Name] = c.newService(s)
}

func (c *Cluster) newService(s config.Service) *service {
	ctx, cancel := context.WithCancel(context.Background())
	svc := &service{Service: s, ctx: ctx, cancel: cancel, used: map[Actor]time.Time{}}
	if s.Type == config.TypeK8s {
		cfg, err := kube.Load(s.Kubeconfig, s.KubeconfigFile)
		var h http.Handler
		if err != nil {
			c.log.Error("k8s service will not work", "service", s.Name, "err", err)
		} else {
			cfg.Dialer = s.Dialer()
			h = cfg.Handler()
		}
		svc.kube = func() (*kube.Config, http.Handler, error) { return cfg, h, err }
	}
	return svc
}

func (c *Cluster) dropService(name string) {
	if old := c.services[name]; old != nil {
		old.cancel()
		delete(c.services, name)
	}
}

// Run connects to other clusters until ctx is cancelled.
func (c *Cluster) Run(ctx context.Context) error {
	c.mu.Lock()
	c.runCtx = ctx
	for _, to := range c.cfg.Connect {
		c.startDialer(to)
	}
	for _, to := range c.state.Connect {
		if !to.Disabled && !c.staticConnect(to.Name) {
			c.startDialer(to.Connect)
		}
	}
	c.mu.Unlock()
	<-ctx.Done()
	return nil
}

// startDialer needs c.mu to be held.
func (c *Cluster) startDialer(to config.Connect) {
	if c.runCtx == nil {
		return // Run will do it
	}
	ctx, cancel := context.WithCancel(c.runCtx)
	d := &dialer{cancel: cancel}
	c.dialers[to.Name] = d
	go func() {
		if err := c.connect(ctx, to, d); err != nil {
			c.setDialError(d, err.Error())
			c.log.Error("cannot connect", "err", err)
		}
	}()
}

func (c *Cluster) setDialError(d *dialer, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d.err = msg
}

// Status describes a cluster for the UI.
type Status struct {
	Name     string
	Self     bool
	Online   bool
	Version  string // of the program, if known
	Services []*pb.Service
	Links    []LinkStatus // how we are connected, at most one per direction
}

type LinkStatus struct {
	Inbound  bool // the other cluster connects to us
	Managed  bool // set up at runtime, not in the config file
	Disabled bool
	Online   bool
	Since    time.Time
	Address  string // outbound only
	Error    string // outbound only
	// AllowManage: the accepting cluster may manage the services of the other.
	AllowManage bool
}

// Clusters returns this cluster followed by all known others sorted by name.
func (c *Cluster) Clusters() []Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	byName := map[string]*Status{}
	add := func(name string, ls LinkStatus) {
		key := linkKey{name, ls.Inbound}
		st := byName[name]
		if st == nil {
			st = &Status{Name: name}
			byName[name] = st
		}
		if l := c.links[key]; l != nil {
			ls.Online, ls.Since = true, l.since
			if ls.Inbound {
				ls.AllowManage = l.peer.Load().Manageable
			}
			st.Version = l.peer.Load().Version
			st.Online = true
		} else if d := c.dialers[name]; d != nil && !ls.Inbound {
			ls.Error = d.err
		}
		if !ls.Inbound {
			ls.AllowManage = c.allowsManage(name)
		}
		st.Links = append(st.Links, ls)
	}
	for _, p := range c.cfg.Peers {
		add(p.Name, LinkStatus{Inbound: true})
	}
	for _, p := range c.state.Peers {
		if !c.staticPeer(p.Name) {
			add(p.Name, LinkStatus{Inbound: true, Managed: true, Disabled: p.Disabled})
		}
	}
	for _, p := range c.cfg.Connect {
		add(p.Name, LinkStatus{Address: p.Address})
	}
	for _, p := range c.state.Connect {
		if !c.staticConnect(p.Name) {
			add(p.Name, LinkStatus{Address: p.Address, Managed: true, Disabled: p.Disabled})
		}
	}
	out := []Status{{Name: c.cfg.Name, Self: true, Online: true, Version: c.cfg.Version, Services: c.announced()}}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		st := byName[name]
		if l := c.linkLocked(name); l != nil {
			st.Services = l.peer.Load().Services
		}
		out = append(out, *st)
	}
	return out
}

// Services returns the services of a cluster, or nil if it is offline.
func (c *Cluster) Services(cluster string) []*pb.Service {
	if cluster == c.cfg.Name {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.announced()
	}
	if l := c.link(cluster); l != nil {
		return l.peer.Load().Services
	}
	return nil
}

// Service looks up one service of a cluster.
func (c *Cluster) Service(cluster, name string) *pb.Service {
	for _, s := range c.Services(cluster) {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// Dial connects to a service of this cluster or of a linked peer. TLS towards the
// service, if any, is already handled by the owning cluster.
func (c *Cluster) Dial(ctx context.Context, cluster, service string) (net.Conn, error) {
	return c.dial(ctx, cluster, service, options{})
}

// DialDatabase is Dial for a user who must not do everything.
func (c *Cluster) DialDatabase(ctx context.Context, cluster, service string, deny access.Level) (net.Conn, error) {
	return c.dial(ctx, cluster, service, options{deny: deny})
}

// DialFiles returns an SFTP connection to the machine behind a terminal
// service, with the same account as the terminal.
func (c *Cluster) DialFiles(ctx context.Context, cluster, service string) (net.Conn, error) {
	return c.dial(ctx, cluster, service, options{files: true})
}

func (c *Cluster) dial(ctx context.Context, cluster, service string, o options) (net.Conn, error) {
	if cluster == c.cfg.Name {
		return c.dialLocal(ctx, cluster, service, o)
	}
	l := c.link(cluster)
	if l == nil {
		return nil, fmt.Errorf("cluster %q is not connected to us", cluster)
	}
	if svc := c.Service(cluster, service); svc != nil && !Supported(svc) {
		return nil, ErrOutdated
	}
	if o.deny != 0 && !slices.Contains(l.peer.Load().Features, featureRestrict) {
		return nil, errors.New("目标集群的版本不支持操作权限控制，请升级")
	}
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	conn, err := l.open(ctx, service, o)
	if err != nil {
		return nil, fmt.Errorf("%s on cluster %s: %w", service, cluster, err)
	}
	return conn, nil
}

// dialLocal only reaches services in our own config; it is the sole place
// where the request of a peer (from) turns into a connection or process.
func (c *Cluster) dialLocal(ctx context.Context, from, name string, o options) (net.Conn, error) {
	c.mu.Lock()
	svc := c.services[name]
	c.mu.Unlock()
	if svc == nil {
		return nil, ErrNotFound
	}
	by := ActorOf(ctx)
	log := c.log.With("service", name, "from_cluster", from, "user", by.User, "address", by.Address)
	var conn net.Conn
	var err error
	if o.files {
		conn, err = c.dialFiles(ctx, log, svc)
	} else {
		conn, err = c.dialService(ctx, log, svc, o.deny)
	}
	if err != nil {
		return nil, err
	}
	return &serviceConn{conn, context.AfterFunc(svc.ctx, func() { conn.Close() })}, nil
}

// serviceConn is closed when its service goes away.
type serviceConn struct {
	net.Conn
	stop func() bool
}

func (s *serviceConn) Close() error {
	s.stop()
	return s.Conn.Close()
}

func (c *Cluster) dialService(ctx context.Context, log *slog.Logger, svc *service, deny access.Level) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	switch {
	case svc.Type == config.TypeShell:
		return openTerminal(log, func() (terminal.Backend, error) { return terminal.StartShell(svc.Command) })
	case svc.IsDatabase():
		log.Info("database opened")
		return database.Open(ctx, svc.Service, deny)
	case svc.Type == config.TypeK8s:
		_, h, err := svc.kube()
		if err != nil {
			return nil, err
		}
		c.logUse(ctx, log, svc)
		ours, theirs := net.Pipe()
		kube.Serve(ours, h)
		return theirs, nil
	case svc.Username != "":
		return openTerminal(log, func() (terminal.Backend, error) { return c.loginSSH(ctx, svc.Service) })
	}
	c.logUse(ctx, log, svc)
	d := svc.Dialer()
	if !svc.UseTLS() {
		return d.DialContext(ctx, "tcp", svc.Addr())
	}
	// TLS ends here, so whoever uses the service speaks plain HTTP/1.1.
	td := &tls.Dialer{NetDialer: d, Config: &tls.Config{
		InsecureSkipVerify: svc.InsecureSkipVerify, // opt-in, for self-signed intranet services
		NextProtos:         []string{"http/1.1"},
	}}
	return td.DialContext(ctx, "tcp", svc.Addr())
}

// logUse logs who uses a service that takes many connections, but not each.
func (c *Cluster) logUse(ctx context.Context, log *slog.Logger, svc *service) {
	c.mu.Lock()
	defer c.mu.Unlock()
	by := ActorOf(ctx)
	if t, ok := svc.used[by]; ok && time.Since(t) < time.Hour {
		return
	}
	maps.DeleteFunc(svc.used, func(_ Actor, t time.Time) bool { return time.Since(t) >= time.Hour })
	svc.used[by] = time.Now()
	log.Info("service used")
}

// dialFiles serves SFTP for a terminal service.
func (c *Cluster) dialFiles(ctx context.Context, log *slog.Logger, svc *service) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	switch {
	case svc.Type == config.TypeShell:
		log.Info("file access opened")
		return terminal.LocalFiles(svc.Command)
	case svc.Type == config.TypeSSH && svc.Username != "":
		keys, err := c.hostKeys()
		if err != nil {
			return nil, err
		}
		log.Info("file access opened")
		return terminal.SSHFiles(ctx, svc.Service, keys, c.log)
	}
	return nil, errors.New("service has no files")
}

// openTerminal serves a terminal over an in-memory connection, so that it
// travels through the tunnel like any other service.
func openTerminal(log *slog.Logger, start func() (terminal.Backend, error)) (net.Conn, error) {
	b, err := start()
	if err != nil {
		return nil, err
	}
	log = log.With("session", newID()[:8])
	log.Info("terminal opened")
	ours, theirs := net.Pipe()
	go func() {
		terminal.Serve(ours, b)
		log.Info("terminal closed")
	}()
	return theirs, nil
}

func (c *Cluster) loginSSH(ctx context.Context, svc config.Service) (terminal.Backend, error) {
	keys, err := c.hostKeys()
	if err != nil {
		return nil, err
	}
	return terminal.LoginSSH(ctx, svc, keys, c.log)
}

// HasHostKey reports whether we remember the host key of one of our services.
func (c *Cluster) HasHostKey(name string) bool {
	id, keys := c.hostKey(name)
	return keys != nil && keys.Get(id) != ""
}

// ForgetHostKey trusts whatever host key the service shows next.
func (c *Cluster) ForgetHostKey(name string) error {
	id, keys := c.hostKey(name)
	if keys == nil {
		return ErrNotFound
	}
	return keys.Delete(id)
}

func (c *Cluster) hostKey(name string) (id string, keys *hostkeys.Store) {
	c.mu.Lock()
	svc := c.services[name]
	c.mu.Unlock()
	if svc == nil || svc.Type != config.TypeSSH || svc.Username == "" {
		return "", nil
	}
	keys, err := c.hostKeys()
	if err != nil {
		return "", nil
	}
	return terminal.HostKeyID(svc.Service), keys
}

// link returns the link over which we can use the services of a peer: only one
// that the peer established.
func (c *Cluster) link(peer string) *link {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.linkLocked(peer)
}

func (c *Cluster) linkLocked(peer string) *link { return c.links[linkKey{peer, true}] }

// addLink publishes a link and returns the function that withdraws it.
func (c *Cluster) addLink(key linkKey, l *link) (remove func()) {
	c.mu.Lock()
	old := c.links[key]
	c.links[key] = l
	c.mu.Unlock()
	l.announce() // services may have changed since the first Register
	if old != nil {
		c.log.Warn("replacing existing link; is the same cluster name used twice?", "peer", key.peer)
		old.cancel()
	}
	return func() {
		c.mu.Lock()
		if c.links[key] == l {
			delete(c.links, key)
		}
		c.mu.Unlock()
	}
}

// register is what we announce to a peer.
func (c *Cluster) register(peer string) *pb.Register {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := &pb.Register{Cluster: c.cfg.Name, Services: c.announced(), Manageable: c.allowsManage(peer), Version: c.cfg.Version, Features: features}
	if r.Manageable {
		c.addManagement(r.Services)
	}
	return r
}

// announced needs c.mu to be held.
func (c *Cluster) announced() []*pb.Service {
	var out []*pb.Service
	for _, name := range slices.Sorted(maps.Keys(c.services)) {
		s := c.services[name]
		p := &pb.Service{Name: s.Name, Target: s.Target, HostHeader: s.HostHeader, AllowedRoles: s.AllowedRoles}
		switch {
		case s.Type == config.TypeShell:
			p.Type, p.Target = pb.ServiceType_SERVICE_TYPE_TERMINAL, localUser()
			// It gives access to all that we keep, including credentials.
			if len(p.AllowedRoles) == 0 {
				p.AllowedRoles = []string{AdminRole}
			}
		case s.IsDatabase():
			p.Type, p.Target = pb.ServiceType_SERVICE_TYPE_MYSQL, s.Username+"@"+s.Target
			if s.Type == config.TypePostgres {
				p.Type = pb.ServiceType_SERVICE_TYPE_POSTGRES
			}
		case s.Type == config.TypeK8s:
			p.Type = pb.ServiceType_SERVICE_TYPE_K8S
			if k, _, err := s.kube(); err == nil {
				p.Target = k.Server.Host
			}
		case s.Username != "":
			p.Type, p.Target = pb.ServiceType_SERVICE_TYPE_TERMINAL, s.Username+"@"+s.Target
		case s.Type == config.TypeSSH:
			p.Type = pb.ServiceType_SERVICE_TYPE_SSH
		case s.Type == config.TypeWeb:
			p.Type = pb.ServiceType_SERVICE_TYPE_WEB
		}
		out = append(out, p)
	}
	return out
}

// localUser tells users as whom and where a shell runs.
func localUser() string {
	host, _ := os.Hostname()
	if u, err := user.Current(); err == nil {
		return u.Username + "@" + host
	}
	return host
}

func (c *Cluster) registerMsg(peer string) *pb.ControlMessage {
	return &pb.ControlMessage{Msg: &pb.ControlMessage_Register{Register: c.register(peer)}}
}

// checkRegister validates what a peer announced. It leaves out services that it
// objects to, as the rules may have changed; the others can still be used.
func (c *Cluster) checkRegister(m *pb.ControlMessage, peer string) (*pb.Register, error) {
	r := m.GetRegister()
	if r == nil {
		return nil, errors.New("first message must be Register")
	}
	if r.Cluster != peer {
		return nil, fmt.Errorf("expected cluster %q but it calls itself %q", peer, r.Cluster)
	}
	if len(r.Services) > maxServices {
		return nil, errors.New("too many services")
	}
	r.Version = clip(r.Version)
	seen := map[string]bool{}
	r.Services = slices.DeleteFunc(r.Services, func(s *pb.Service) bool {
		if !config.ValidName(s.Name) || seen[s.Name] || strings.ContainsAny(s.HostHeader, "\r\n/ ") {
			c.log.Warn("ignoring a service with an invalid or duplicate name, or an invalid host_header", "peer", peer, "service", clip(s.Name))
			return true
		}
		seen[s.Name] = true
		return false
	})
	return r, nil
}

func newID() string { return rand.Text() }
