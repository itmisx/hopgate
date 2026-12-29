// Package config loads and validates the YAML file of a cluster.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/itmisx/hopgate/internal/store"
	"gopkg.in/yaml.v3"
)

const (
	TypeWeb = "web"
	TypeSSH = "ssh"
	// TypeShell is a shell on the machine the cluster runs on.
	TypeShell    = "shell"
	TypeMySQL    = "mysql"
	TypePostgres = "postgres"
	TypeK8s      = "k8s"

	minTokenLen = 16
	maxNameLen  = 30
)

// Names become DNS labels in the form "<service>--<cluster>", so they must not
// contain a double dash themselves.
var nameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ValidName(s string) bool { return len(s) <= maxNameLen && nameRE.MatchString(s) }

// Config describes one cluster. There are no roles: a cluster accepts links if Listen
// is set, dials every entry in Connect, and serves the web UI if HTTP is set.
type Config struct {
	Version string `yaml:"-"` // of the program

	Name     string    `yaml:"name"`
	Listen   *Listener `yaml:"listen"`
	Peers    []Peer    `yaml:"peers"`
	Connect  []Connect `yaml:"connect"`
	Services []Service `yaml:"services"`
	HTTP     *HTTP     `yaml:"http"`
	DataDir  string    `yaml:"data_dir"`
	// Database is the address of a MySQL or PostgreSQL server for all but the
	// recordings and the audit log. Without it, SQLite in DataDir is used.
	Database string   `yaml:"database"`
	Standby  *Standby `yaml:"standby"`
}

// Standby is for several pods in Kubernetes that share DataDir. Only the one
// that holds the lease works, another takes over when it fails.
type Standby struct {
	Lease string `yaml:"lease"`
}

type Listener struct {
	Address string `yaml:"address"`
}

func (l Listener) validate(name string) error {
	if l.Address == "" {
		return fmt.Errorf("%s.address is required", name)
	}
	return nil
}

// Peer is a cluster allowed to connect to us.
type Peer struct {
	Name  string `yaml:"name"`
	Token string `yaml:"token"`
}

// Connect is a cluster we connect to.
type Connect struct {
	// Name must match what the remote cluster calls itself.
	Name    string `yaml:"name" json:"name"`
	Address string `yaml:"address" json:"address"`
	// Token is "<token>.<fingerprint>", see SplitToken.
	Token string `yaml:"token" json:"token"`
	// AllowManage lets administrators of the remote cluster add, change and
	// remove our services, except for shells.
	AllowManage bool `yaml:"allow_manage" json:"allow_manage,omitempty"`
}

func (c Connect) Validate() error {
	if err := validateName("connect", c.Name); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(c.Address); err != nil {
		return fmt.Errorf("connect %q: address must be host:port: %w", c.Name, err)
	}
	token, _, ok := SplitToken(c.Token)
	if !ok {
		return fmt.Errorf("connect %q: incomplete token; use what \"hopgate -c config.yaml token <name of this cluster>\" prints on the other side", c.Name)
	}
	if err := validateToken(token); err != nil {
		return fmt.Errorf("connect %q: %w", c.Name, err)
	}
	return nil
}

var fingerprintRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// JoinToken combines what we prove our identity with and the fingerprint of the
// certificate by which we recognize the other cluster.
func JoinToken(token, fingerprint string) string { return token + "." + fingerprint }

// SplitToken undoes JoinToken. It fails if there is no fingerprint.
func SplitToken(s string) (token, fingerprint string, ok bool) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 || !fingerprintRE.MatchString(s[i+1:]) {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

type HTTP struct {
	Listener `yaml:",inline"`
	// Without a certificate, the console uses plain HTTP.
	TLSCert string `yaml:"tls_cert"`
	TLSKey  string `yaml:"tls_key"`
	// PublicURL is what users type in the browser.
	PublicURL string `yaml:"public_url"`
	// Subdomains gives each web service its own host name below that of
	// PublicURL. Otherwise they share PublicURL. Needs wildcard DNS and certificate.
	Subdomains bool `yaml:"subdomains"`

	// OIDC adds single sign-on. Without it, administrators may do so in the
	// console. DisablePasswordLogin leaves it as the only way.
	OIDC                 *OIDC `yaml:"oidc"`
	DisablePasswordLogin bool  `yaml:"disable_password_login"`

	// RecordingDays is how long recordings and the audit log are kept: 90 days
	// if not set, forever if negative.
	RecordingDays int `yaml:"recording_days"`
	// RecordingGB is how much room recordings may take, before the oldest ones
	// are removed: 10 GB if not set, unlimited if negative.
	RecordingGB int `yaml:"recording_gb"`

	// TrustedProxies are addresses or networks of reverse proxies in front of
	// us, whose X-Forwarded-For tells who the client is.
	TrustedProxies []string `yaml:"trusted_proxies"`
	proxies        []netip.Prefix
}

// OIDC describes this application's registration at an OpenID Connect provider.
type OIDC struct {
	Issuer       string `yaml:"issuer" json:"issuer"`
	ClientID     string `yaml:"client_id" json:"client_id"`
	ClientSecret string `yaml:"client_secret" json:"client_secret"`
	// Label is the text of the login button.
	Label string `yaml:"label" json:"label"`
	// Scopes are requested in addition to openid.
	Scopes     []string `yaml:"scopes" json:"scopes"`
	RolesClaim string   `yaml:"roles_claim" json:"roles_claim"`

	// RoleMapping says which role of this cluster a role at the provider stands
	// for, which may be admin. Users with any of these roles may log in.
	RoleMapping map[string]string `yaml:"role_mapping" json:"role_mapping,omitempty"`
	// AllowAll lets in the others too: everyone the provider knows.
	AllowAll bool `yaml:"allow_all" json:"allow_all"`
}

// Validate also fills in defaults.
func (o *OIDC) Validate() error {
	u, err := url.Parse(o.Issuer)
	if err != nil || u.Hostname() == "" || u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return errors.New("http.oidc.issuer must be an https:// URL")
	}
	if o.ClientID == "" {
		return errors.New("http.oidc.client_id is required")
	}
	if !o.AllowAll && len(o.RoleMapping) == 0 {
		return errors.New("http.oidc: say who may log in with role_mapping or allow_all")
	}
	for from, to := range o.RoleMapping {
		if from == "" || to == "" {
			return errors.New("http.oidc.role_mapping: both the role at the provider and the one here are required")
		}
	}
	if o.Label == "" {
		o.Label = "单点登录"
	}
	if o.Scopes == nil {
		o.Scopes = []string{"profile", "email"}
	}
	if o.RolesClaim == "" {
		o.RolesClaim = "roles"
	}
	return nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

type Service struct {
	Name string `yaml:"name" json:"name"`
	Type string `yaml:"type" json:"type"`
	// Target is host:port for ssh and databases, and http(s)://host[:port] for web.
	Target             string `yaml:"target" json:"target,omitempty"`
	HostHeader         string `yaml:"host_header" json:"host_header,omitempty"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify" json:"insecure_skip_verify,omitempty"`

	// AllowedRoles limits the service to users who have one of these roles at
	// the cluster where they log in. Empty means everyone who can log in, or only
	// administrators for a shell.
	AllowedRoles []string `yaml:"allowed_roles" json:"allowed_roles,omitempty"`

	// Required for databases and optional for ssh. With a username this cluster
	// logs in itself; the credentials never leave the cluster.
	Username       string `yaml:"username" json:"username,omitempty"`
	Password       string `yaml:"password" json:"password,omitempty"`
	PrivateKeyFile string `yaml:"private_key_file" json:"private_key_file,omitempty"`
	// PrivateKey is the content of a key file.
	PrivateKey string `yaml:"-" json:"private_key,omitempty"`

	// Optional for shell; the default is the login shell of the user.
	Command string `yaml:"command" json:"command,omitempty"`

	// Database to start with, for mysql and postgres.
	Database string `yaml:"database" json:"database,omitempty"`

	// For k8s. Without it, the service account of the pod we run in is used.
	KubeconfigFile string `yaml:"kubeconfig_file" json:"kubeconfig_file,omitempty"`
	// Kubeconfig is the content of such a file.
	Kubeconfig string `yaml:"-" json:"kubeconfig,omitempty"`

	// NoLocal is set for services whose address was not chosen by an
	// administrator of this cluster. They must not lead to this machine itself,
	// see Dialer.
	NoLocal bool `yaml:"-" json:"no_local,omitempty"`

	addr string
	tls  bool
}

// ErrLocal is why Dialer refuses an address.
var ErrLocal = errors.New("该地址指向集群所在主机、链路本地网络或云平台元数据服务，仅可由该集群的 admin 角色在其控制台中添加")

// localNets are, besides loopback and link-local addresses, where cloud
// providers tell a machine its secrets.
var localNets = []netip.Prefix{
	netip.MustParsePrefix("100.100.100.200/32"), netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("fd20:ce::254/128"),
}

func isLocal(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	return ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || slices.ContainsFunc(localNets, func(p netip.Prefix) bool { return p.Contains(ip) }) || isOwn(ip)
}

// isOwn tells whether this machine has the address. Its firewall may let itself
// use what is closed to others.
func isOwn(ip netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	return err != nil || slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		if !ok {
			return false
		}
		own, _ := netip.AddrFromSlice(n.IP)
		return own.Unmap() == ip
	})
}

// Dialer connects to the service. All connections to services have to use it.
func (s Service) Dialer() *net.Dialer {
	d := &net.Dialer{}
	if s.NoLocal {
		// This sees what a name was resolved to, for every attempt.
		d.Control = func(_, address string, _ syscall.RawConn) error {
			if ap, err := netip.ParseAddrPort(address); err != nil || isLocal(ap.Addr()) {
				return ErrLocal
			}
			return nil
		}
	}
	return d
}

// IsDatabase reports whether it is a mysql or postgres service.
func (s Service) IsDatabase() bool { return s.Type == TypeMySQL || s.Type == TypePostgres }

// Addr is the host:port to dial; valid after validation.
func (s Service) Addr() string { return s.addr }

// UseTLS reports whether the target is an https:// service.
func (s Service) UseTLS() bool { return s.tls }

// Validate checks the service and prepares Addr and UseTLS.
func (s *Service) Validate() error {
	if err := validateName("service", s.Name); err != nil {
		return err
	}
	if len(s.AllowedRoles) > 100 || slices.ContainsFunc(s.AllowedRoles, func(r string) bool { return strings.TrimSpace(r) == "" || len(r) > 200 }) {
		return fmt.Errorf("service %q: allowed_roles must be up to 100 names", s.Name)
	}
	if s.Type != TypeWeb && (s.HostHeader != "" || s.InsecureSkipVerify) {
		return fmt.Errorf("service %q: host_header and insecure_skip_verify only apply to web services", s.Name)
	}
	if s.Type != TypeSSH && !s.IsDatabase() && (s.Username != "" || s.Password != "") {
		return fmt.Errorf("service %q: username and password only apply to ssh, mysql and postgres services", s.Name)
	}
	if s.Type != TypeSSH && (s.PrivateKeyFile != "" || s.PrivateKey != "") {
		return fmt.Errorf("service %q: private_key_file only applies to ssh services", s.Name)
	}
	if !s.IsDatabase() && s.Database != "" {
		return fmt.Errorf("service %q: database only applies to mysql and postgres services", s.Name)
	}
	if s.Type != TypeK8s && (s.KubeconfigFile != "" || s.Kubeconfig != "") {
		return fmt.Errorf("service %q: kubeconfig_file only applies to k8s services", s.Name)
	}
	if s.Type != TypeShell && s.Command != "" {
		return fmt.Errorf("service %q: command only applies to shell services", s.Name)
	}
	switch s.Type {
	case TypeShell:
		if s.Target != "" {
			return fmt.Errorf("service %q: a shell always runs on this machine, remove target", s.Name)
		}
	case TypeSSH:
		if (s.Username != "") != (s.Password != "" || s.PrivateKeyFile != "" || s.PrivateKey != "") {
			return fmt.Errorf("service %q: set username together with password or private_key_file", s.Name)
		}
		if _, _, err := net.SplitHostPort(s.Target); err != nil {
			return fmt.Errorf("service %q: target must be host:port: %w", s.Name, err)
		}
		s.addr = s.Target
	case TypeMySQL, TypePostgres:
		if s.Username == "" {
			return fmt.Errorf("service %q: username is missing", s.Name)
		}
		if _, _, err := net.SplitHostPort(s.Target); err != nil {
			return fmt.Errorf("service %q: target must be host:port: %w", s.Name, err)
		}
		s.addr = s.Target
	case TypeK8s:
		if s.Target != "" {
			return fmt.Errorf("service %q: the address comes from the kubeconfig, remove target", s.Name)
		}
	case TypeWeb:
		u, err := url.Parse(s.Target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("service %q: target must look like http://host:port or https://host:port", s.Name)
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			return fmt.Errorf("service %q: target must not contain a path, query or credentials", s.Name)
		}
		s.tls = u.Scheme == "https"
		port := u.Port()
		if port == "" {
			port = map[bool]string{true: "443", false: "80"}[s.tls]
		}
		s.addr = net.JoinHostPort(u.Hostname(), port)
	default:
		return fmt.Errorf("service %q: type must be one of %s", s.Name, strings.Join([]string{TypeWeb, TypeSSH, TypeShell, TypeMySQL, TypePostgres, TypeK8s}, ", "))
	}
	return nil
}

func Load(path string) (*Config, error) {
	c := &Config{DataDir: "data"}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true) // catch typos instead of silently ignoring them
	if err := d.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, c.Validate()
}

func (c *Config) Validate() error {
	if err := validateName("cluster", c.Name); err != nil {
		return err
	}
	if c.Listen == nil && len(c.Connect) == 0 && c.HTTP == nil {
		return errors.New("nothing to do: configure at least one of listen, connect or http")
	}

	if c.Database != "" {
		if err := store.ParseURL(c.Database); err != nil {
			return fmt.Errorf("database %w", err)
		}
	}
	if c.Standby != nil {
		if c.Standby.Lease == "" {
			return errors.New("standby.lease is required")
		}
		if c.Database == "" {
			return errors.New("standby needs a MySQL or PostgreSQL server as its database, because SQLite may be damaged on storage shared by several nodes")
		}
	}
	if c.Listen != nil {
		if err := c.Listen.validate("listen"); err != nil {
			return err
		}
	} else if len(c.Peers) > 0 {
		return errors.New("peers is set but listen is not")
	}
	seen := map[string]bool{c.Name: true}
	for _, p := range c.Peers {
		if err := validateName("peer", p.Name); err != nil {
			return err
		}
		if seen[p.Name] {
			return fmt.Errorf("peer %q is listed twice or has this cluster's own name", p.Name)
		}
		seen[p.Name] = true
		if err := validateToken(p.Token); err != nil {
			return fmt.Errorf("peer %q: %w", p.Name, err)
		}
	}

	seen = map[string]bool{c.Name: true}
	for _, p := range c.Connect {
		if err := p.Validate(); err != nil {
			return err
		}
		if seen[p.Name] {
			return fmt.Errorf("connect %q is listed twice or has this cluster's own name", p.Name)
		}
		seen[p.Name] = true
	}

	seen = map[string]bool{}
	for i := range c.Services {
		s := &c.Services[i]
		if err := s.Validate(); err != nil {
			return err
		}
		if seen[s.Name] {
			return fmt.Errorf("duplicate service %q", s.Name)
		}
		seen[s.Name] = true
	}

	if c.HTTP != nil {
		return c.HTTP.validate()
	}
	return nil
}

func (h *HTTP) TLS() bool { return h.TLSCert != "" }

func (h *HTTP) validate() error {
	if err := h.Listener.validate("http"); err != nil {
		return err
	}
	if (h.TLSCert == "") != (h.TLSKey == "") {
		return errors.New("http: tls_cert and tls_key must be set together")
	}
	u, err := ParseOrigin(h.PublicURL)
	if err != nil {
		return fmt.Errorf("http.public_url %w", err)
	}
	if h.Subdomains && net.ParseIP(u.Hostname()) != nil {
		return errors.New("http.subdomains needs a domain name in public_url")
	}
	if h.OIDC != nil {
		if err := h.OIDC.Validate(); err != nil {
			return err
		}
	} else if h.DisablePasswordLogin {
		return errors.New("http.disable_password_login needs http.oidc, or nobody could log in")
	}
	for _, p := range h.TrustedProxies {
		prefix, err := netip.ParsePrefix(p)
		if ip, err2 := netip.ParseAddr(p); err2 == nil {
			prefix, err = ip.Prefix(ip.BitLen())
		}
		if err != nil {
			return fmt.Errorf("http.trusted_proxies: %q must be an address like 10.0.0.5 or a network like 10.0.0.0/8", p)
		}
		h.proxies = append(h.proxies, prefix)
	}
	if h.RecordingDays == 0 {
		h.RecordingDays = 90
	}
	if h.RecordingGB == 0 {
		h.RecordingGB = 10
	}
	return nil
}

// Proxies is TrustedProxies; valid after validation.
func (h *HTTP) Proxies() []netip.Prefix { return h.proxies }

// ParseOrigin parses a URL that consists of scheme and host only. The result
// is lower case and has no default port, as browsers write it.
func ParseOrigin(s string) (*url.URL, error) {
	u, err := url.Parse(strings.ToLower(s))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("must look like https://tunnel.example.com")
	}
	def := map[string]string{"http": ":80", "https": ":443"}[u.Scheme]
	return &url.URL{Scheme: u.Scheme, Host: strings.TrimSuffix(u.Host, def)}, nil
}

func validateName(kind, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("%s name %q: use up to %d lowercase letters, digits and single dashes", kind, name, maxNameLen)
	}
	return nil
}

func validateToken(t string) error {
	if len(t) < minTokenLen || strings.ContainsAny(t, " \t\r\n") {
		return fmt.Errorf("token must be at least %d characters without spaces; generate one with: openssl rand -hex 32", minTokenLen)
	}
	return nil
}
