package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/store"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

const joinTokenTTL = time.Hour

// state is what users set up at runtime. It adds to the config file, which
// wins where both use the same name.
type state struct {
	Services []config.Service `json:"services"`
	Peers    []peer           `json:"peers"`   // clusters that joined us
	Connect  []joined         `json:"connect"` // clusters we joined
}

type peer struct {
	Name           string `json:"name"`
	CredentialHash string `json:"credential_hash"`
	Disabled       bool   `json:"disabled,omitempty"`
}

type joined struct {
	config.Connect
	Disabled bool `json:"disabled,omitempty"`
}

var (
	ErrNotFound = errors.New("对象不存在，可能已被删除")
	ErrStatic   = errors.New("由配置文件管理，请修改配置文件并重启服务")
	ErrExists   = errors.New("服务名称已存在")
)

func (c *Cluster) loadState() error {
	b, err := c.db.Get(store.Cluster)
	if b == nil && err == nil {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(b, &c.state)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", store.Cluster, err)
	}
	for i := range c.state.Services {
		s := &c.state.Services[i]
		if err := s.Validate(); err != nil {
			return fmt.Errorf("%s: %w", store.Cluster, err)
		}
		if c.staticService(s.Name) {
			c.log.Warn("the config file overrides a service added in the console", "service", s.Name)
			continue
		}
		c.setService(*s)
	}
	return nil
}

// update changes the state if f succeeds and the result could be saved. It
// needs c.mu to be held.
func (c *Cluster) update(f func(st *state) error) error {
	next := state{slices.Clone(c.state.Services), slices.Clone(c.state.Peers), slices.Clone(c.state.Connect)}
	if err := f(&next); err != nil {
		return err
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := c.db.Put(store.Cluster, b); err != nil {
		return err
	}
	c.state = next
	return nil
}

func (c *Cluster) staticService(name string) bool {
	return slices.ContainsFunc(c.cfg.Services, func(s config.Service) bool { return s.Name == name })
}

func (c *Cluster) staticPeer(name string) bool {
	return slices.ContainsFunc(c.cfg.Peers, func(p config.Peer) bool { return p.Name == name })
}

func (c *Cluster) staticConnect(name string) bool {
	return slices.ContainsFunc(c.cfg.Connect, func(p config.Connect) bool { return p.Name == name })
}

func serviceIndex(st *state, name string) int {
	return slices.IndexFunc(st.Services, func(s config.Service) bool { return s.Name == name })
}

// ManagedServices returns the services that were added at runtime, including
// their secrets.
func (c *Cluster) ManagedServices() map[string]config.Service {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]config.Service{}
	for _, s := range c.state.Services {
		if !c.staticService(s.Name) {
			out[s.Name] = s
		}
	}
	return out
}

// managed returns one of the services that were added at runtime.
func (c *Cluster) managed(name string) (config.Service, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := serviceIndex(&c.state, name); i >= 0 && !c.staticService(name) {
		return c.state.Services[i], true
	}
	return config.Service{}, false
}

func (c *Cluster) AddService(s config.Service) error {
	if err := s.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.services[s.Name] != nil {
		return ErrExists
	}
	if len(c.services) >= maxServices {
		return fmt.Errorf("服务数量已达上限（%d 个）", maxServices)
	}
	if err := c.update(func(st *state) error { st.Services = append(st.Services, s); return nil }); err != nil {
		return err
	}
	c.setService(s)
	c.announceAll()
	return nil
}

// UpdateService replaces the service of the same name with what change makes
// of it. Open connections to it end.
func (c *Cluster) UpdateService(name string, change func(old config.Service) (config.Service, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.staticService(name) {
		return ErrStatic
	}
	var s config.Service
	if err := c.update(func(st *state) error {
		i := serviceIndex(st, name)
		if i < 0 {
			return ErrNotFound
		}
		var err error
		if s, err = change(st.Services[i]); err != nil {
			return err
		}
		s.Name = name
		if err := s.Validate(); err != nil {
			return err
		}
		st.Services[i] = s
		return nil
	}); err != nil {
		return err
	}
	c.setService(s)
	c.announceAll()
	return nil
}

func (c *Cluster) RemoveService(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.staticService(name) {
		return ErrStatic
	}
	if err := c.update(func(st *state) error {
		i := serviceIndex(st, name)
		if i < 0 {
			return ErrNotFound
		}
		st.Services = slices.Delete(st.Services, i, i+1)
		return nil
	}); err != nil {
		return err
	}
	c.dropService(name)
	c.announceAll()
	keys, err := c.hostKeys()
	if err == nil {
		err = keys.DeleteService(name)
	}
	if err != nil {
		c.log.Warn("cannot remove the host key of a removed service", "service", name, "err", err)
	}
	return nil
}

func (c *Cluster) announceAll() {
	for _, l := range c.links {
		l.announce()
	}
}

func hash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func sameHash(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// NewJoinToken allows one other cluster to join. Tokens don't survive a restart.
//
// The token tells the other cluster the fingerprint, too, as it gets there on a
// way that the administrator trusts.
func (c *Cluster) NewJoinToken() (token string, expires time.Time) {
	token, expires = newID(), time.Now().Add(joinTokenTTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, t := range c.tokens {
		if time.Now().After(t) {
			delete(c.tokens, k)
		}
	}
	c.tokens[hash(token)] = expires
	return config.JoinToken(token, c.fingerprint), expires
}

// admit accepts a new cluster and returns its permanent credential.
func (c *Cluster) admit(name, token string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.tokens[hash(token)]; !ok || time.Now().After(t) {
		return "", status.Error(codes.Unauthenticated, "加入令牌无效、已使用或已过期，请在目标集群的控制台中重新生成")
	}
	if !config.ValidName(name) {
		return "", status.Error(codes.InvalidArgument, "集群名称无效")
	}
	if name == c.cfg.Name {
		return "", status.Errorf(codes.AlreadyExists, "集群名称冲突（%s），请修改其中一个集群的 name 配置", name)
	}
	if c.staticPeer(name) || slices.ContainsFunc(c.state.Peers, func(p peer) bool { return p.Name == name }) {
		return "", status.Errorf(codes.AlreadyExists, "目标集群中已存在名为 %s 的集群。如需重新加入，请先在目标集群的控制台中移除该集群", name)
	}
	credential := newID()
	if err := c.update(func(st *state) error {
		st.Peers = append(st.Peers, peer{Name: name, CredentialHash: hash(credential)})
		return nil
	}); err != nil {
		c.log.Error("cannot save new cluster", "err", err)
		return "", status.Error(codes.Internal, "目标集群保存失败，请查看其日志")
	}
	delete(c.tokens, hash(token))
	c.log.Info("cluster joined", "cluster", name)
	return credential, nil
}

// checkPeer authenticates a cluster that connects to us.
func (c *Cluster) checkPeer(name, credential string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := hash(credential)
	for _, p := range c.cfg.Peers {
		if p.Name == name && sameHash(got, hash(p.Token)) {
			return nil
		}
	}
	for _, p := range c.state.Peers {
		if p.Name == name && sameHash(got, p.CredentialHash) && !c.staticPeer(name) {
			if p.Disabled {
				return status.Error(codes.PermissionDenied, "目标集群已停用此连接")
			}
			return nil
		}
	}
	return status.Error(codes.Unauthenticated, "目标集群拒绝认证：本集群可能已被移除，或名称、令牌不匹配")
}

// Join connects this cluster to another one, permanently. to.Token is a join
// token from there; to.Name is not needed. It returns the other cluster's name.
func (c *Cluster) Join(ctx context.Context, to config.Connect) (string, error) {
	token, fingerprint, ok := config.SplitToken(strings.TrimSpace(to.Token))
	if !ok {
		return "", errors.New("加入令牌不完整，请在目标集群的控制台中重新复制")
	}
	cc, err := newClient(to.Address, fingerprint)
	if err != nil {
		return "", err
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	resp, err := pb.NewTunnelClient(cc).Join(ctx, &pb.JoinRequest{Cluster: c.cfg.Name, Token: token})
	if err != nil {
		if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded {
			return "", fmt.Errorf("无法连接 %s，请检查地址和网络：%w", to.Address, plainError(err))
		}
		return "", plainError(err)
	}
	to.Name, to.Token = resp.Cluster, config.JoinToken(resp.Credential, fingerprint)
	if err := to.Validate(); err != nil {
		return "", err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.staticConnect(to.Name) {
		return "", fmt.Errorf("集群 %s %w", to.Name, ErrStatic)
	}
	if err := c.update(func(st *state) error {
		// An existing entry is stale, or the other side would have refused.
		st.Connect = slices.DeleteFunc(st.Connect, func(j joined) bool { return j.Name == to.Name })
		st.Connect = append(st.Connect, joined{Connect: to})
		return nil
	}); err != nil {
		return "", err
	}
	c.cut(linkKey{to.Name, false})
	c.startDialer(to)
	return to.Name, nil
}

// cut ends a link and, for outbound ones, the attempts to restore it.
func (c *Cluster) cut(key linkKey) {
	if d := c.dialers[key.peer]; d != nil && !key.inbound {
		d.cancel()
		delete(c.dialers, key.peer)
	}
	if l := c.links[key]; l != nil {
		l.cancel()
		delete(c.links, key)
	}
}

// SetLinkEnabled suspends or resumes the connection with another cluster.
func (c *Cluster) SetLinkEnabled(name string, inbound, enabled bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if inbound && c.staticPeer(name) || !inbound && c.staticConnect(name) {
		return ErrStatic
	}
	if err := c.update(func(st *state) error {
		if inbound {
			for i := range st.Peers {
				if st.Peers[i].Name == name {
					st.Peers[i].Disabled = !enabled
					return nil
				}
			}
			return ErrNotFound
		}
		for i := range st.Connect {
			if st.Connect[i].Name == name {
				st.Connect[i].Disabled = !enabled
				return nil
			}
		}
		return ErrNotFound
	}); err != nil {
		return err
	}
	if !enabled {
		c.cut(linkKey{name, inbound})
		return nil
	}
	if !inbound && c.dialers[name] == nil {
		for _, j := range c.state.Connect {
			if j.Name == name {
				c.startDialer(j.Connect)
			}
		}
	}
	return nil
}

// RemoveLink forgets another cluster. Joining again takes a new token.
func (c *Cluster) RemoveLink(name string, inbound bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if inbound && c.staticPeer(name) || !inbound && c.staticConnect(name) {
		return ErrStatic
	}
	if err := c.update(func(st *state) error {
		before := len(st.Peers) + len(st.Connect)
		if inbound {
			st.Peers = slices.DeleteFunc(st.Peers, func(p peer) bool { return p.Name == name })
		} else {
			st.Connect = slices.DeleteFunc(st.Connect, func(j joined) bool { return j.Name == name })
		}
		if len(st.Peers)+len(st.Connect) == before {
			return ErrNotFound
		}
		return nil
	}); err != nil {
		return err
	}
	c.cut(linkKey{name, inbound})
	return nil
}
