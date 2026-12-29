package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/itmisx/hopgate/internal/config"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// manageTimeout covers testing a service, which takes up to dialTimeout.
const manageTimeout = 20 * time.Second

var (
	// ErrNoAnswer means that a change may or may not have been made.
	ErrNoAnswer   = errors.New("目标集群未响应，修改可能已生效，请刷新页面确认")
	errNotAllowed = errors.New("目标集群未授权本集群管理其服务")
	errShell      = errors.New("本机终端仅可在其所属集群中管理")
	errAdminOnly  = errors.New("仅 admin 角色可管理本机终端，或添加使用 Pod ServiceAccount 的 Kubernetes 服务")
)

// ServiceChange is what an administrator wants to do with the service that is
// named in the form.
type ServiceChange struct {
	Action pb.ManageAction
	Form   Form
	Actor  Actor
	// Limited is set if the user is no administrator of this cluster. Local
	// terminals, the ServiceAccount of our Pod and addresses of this machine are
	// out of bounds then.
	Limited bool
}

// Done describes a change: Message is for the user, the rest for the log.
type Done struct{ Message, Type, Detail string }

// OnManaged sets what is called after a peer changed one of our services.
func (c *Cluster) OnManaged(f func(peer string, ch ServiceChange, done Done)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onManaged = f
}

// Manage changes a service of this cluster, or of a peer that allows it.
func (c *Cluster) Manage(ctx context.Context, cluster string, ch ServiceChange) (Done, error) {
	if cluster == c.cfg.Name {
		return c.manage(ctx, "", ch)
	}
	l := c.link(cluster)
	if l == nil {
		return Done{}, fmt.Errorf("集群 %s 不在线", cluster)
	}
	if !l.peer.Load().Manageable {
		return Done{}, errNotAllowed
	}
	form, err := json.Marshal(ch.Form)
	if err != nil {
		return Done{}, err
	}
	if ch.Action != pb.ManageAction_MANAGE_ACTION_TEST && ch.Action != pb.ManageAction_MANAGE_ACTION_TEST_EDIT {
		ctx = context.WithoutCancel(ctx) // it has to be logged even if the browser is gone
	}
	ctx, cancel := context.WithTimeout(ctx, manageTimeout)
	defer cancel()
	r, err := l.manage(ctx, &pb.ManageRequest{
		Id: newID(), Action: ch.Action, Service: ch.Form.Name, Form: form, Actor: ch.Actor.proto(),
	})
	if err != nil {
		return Done{}, err
	}
	if r.Error != "" {
		return Done{}, errorOf(r.Code, r.Error)
	}
	return Done{Message: r.Message, Type: r.Type, Detail: r.Detail}, nil
}

// manage does what the user, or a peer if from is set, asks for.
func (c *Cluster) manage(ctx context.Context, from string, ch ServiceChange) (Done, error) {
	name := ch.Form.Name
	old, exists := c.managed(name)
	// Peers get access to our network, but not to this machine. See also NoLocal.
	check := func(s config.Service) error {
		switch {
		case from == "" && ch.Limited && (s.Type == config.TypeShell || s.Type == config.TypeK8s && s.Kubeconfig == "" && !exists):
			return errAdminOnly
		case from == "":
		case s.Type == config.TypeShell:
			return errShell
		case s.Type == config.TypeK8s && s.Kubeconfig == "" && !exists:
			return errors.New("请填写 kubeconfig。如需使用 Pod 的 ServiceAccount，请在其所属集群中添加")
		}
		return nil
	}
	parse := func(old config.Service) (config.Service, error) {
		s, err := ch.Form.service(old)
		if err == nil {
			err = check(s)
		}
		// What counts is who has chosen the address, not who edits the rest.
		if s.NoLocal = old.NoLocal; s.Target != old.Target || s.Kubeconfig != old.Kubeconfig {
			s.NoLocal = from != "" || ch.Limited
		}
		return s, err
	}
	done := func(s config.Service) Done { return Done{Type: kind(s), Detail: describe(s)} }

	switch ch.Action {
	case pb.ManageAction_MANAGE_ACTION_ADD:
		exists = false
		s, err := parse(config.Service{})
		if err != nil {
			return Done{}, err
		}
		return done(s), c.AddService(s)
	case pb.ManageAction_MANAGE_ACTION_EDIT:
		var s config.Service
		err := c.UpdateService(name, func(old config.Service) (_ config.Service, err error) {
			s, err = parse(old)
			return s, err
		})
		return done(s), err
	case pb.ManageAction_MANAGE_ACTION_REMOVE:
		if err := check(old); err != nil {
			return Done{}, err
		}
		return done(old), c.RemoveService(name)
	case pb.ManageAction_MANAGE_ACTION_TEST, pb.ManageAction_MANAGE_ACTION_TEST_EDIT:
		if ch.Action == pb.ManageAction_MANAGE_ACTION_TEST {
			old, exists = config.Service{}, false
		} else if !exists {
			return Done{}, ErrNotFound
		}
		s, err := parse(old)
		if err != nil {
			return Done{}, err
		}
		found, err := c.TestService(ctx, s)
		return Done{Message: found}, err
	case pb.ManageAction_MANAGE_ACTION_RESET_HOST_KEY:
		return Done{Type: "terminal"}, c.ForgetHostKey(name)
	}
	return Done{}, errUnsupported
}

// allowsManage reports whether a peer that we connect to may manage our
// services. It needs c.mu to be held.
func (c *Cluster) allowsManage(peer string) bool {
	for _, to := range c.cfg.Connect {
		if to.Name == peer {
			return to.AllowManage
		}
	}
	for _, to := range c.state.Connect {
		if to.Name == peer {
			return to.AllowManage
		}
	}
	return false
}

// SetAllowManage lets a cluster we joined manage our services, or stops that.
func (c *Cluster) SetAllowManage(peer string, allow bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.staticConnect(peer) {
		return ErrStatic
	}
	if err := c.update(func(st *state) error {
		for i := range st.Connect {
			if st.Connect[i].Name == peer {
				st.Connect[i].AllowManage = allow
				return nil
			}
		}
		return ErrNotFound
	}); err != nil {
		return err
	}
	c.announceAll()
	return nil
}

// managedBy answers the request of a peer. This is where it is authorized,
// whatever we announced before.
func (c *Cluster) managedBy(ctx context.Context, peer string, r *pb.ManageRequest) *pb.ManageReply {
	fail := func(err error) *pb.ManageReply {
		return &pb.ManageReply{Id: r.Id, Error: err.Error(), Code: codeOf(err)}
	}
	by := actorFrom(r.Actor)
	c.mu.Lock()
	allowed, onManaged := c.allowsManage(peer), c.onManaged
	c.mu.Unlock()
	log := c.log.With("peer", peer, "user", by.User, "address", by.Address, "action", r.Action, "service", r.Service)
	if !allowed {
		log.Warn("refused to let a peer manage services")
		return fail(errNotAllowed)
	}
	form, err := parseForm(r.Form)
	if err == nil {
		err = understood(r)
	}
	if err != nil {
		log.Warn("a peer asks for something that this version doesn't know", "err", err)
		return fail(errUnsupported)
	}
	form.Name = r.Service
	ch := ServiceChange{Action: r.Action, Form: form, Actor: by}
	done, err := c.manage(ctx, peer, ch)
	if err != nil {
		log.Warn("request of peer failed", "err", err)
		return fail(err)
	}
	log.Info("request of peer done")
	if onManaged != nil {
		onManaged(peer, ch, done)
	}
	return &pb.ManageReply{Id: r.Id, Message: done.Message, Type: done.Type, Detail: done.Detail}
}

// addManagement adds to an announcement what a peer that may manage our
// services needs to know. It needs c.mu to be held.
func (c *Cluster) addManagement(services []*pb.Service) {
	for _, p := range services {
		s := c.services[p.Name]
		p.HostKey = s.Type == config.TypeSSH && s.Username != ""
		if !c.staticService(s.Name) && s.Type != config.TypeShell {
			p.Settings, _ = json.Marshal(formOf(s.Service))
		}
	}
}

// Settings returns the form of a service that we may edit, or nil. Without
// knowing all of its settings, editing it would lose some.
func (c *Cluster) Settings(cluster string, svc *pb.Service) *Form {
	if cluster == c.cfg.Name {
		if s, ok := c.managed(svc.Name); ok {
			return formOf(s)
		}
		return nil
	}
	f, err := parseForm(svc.Settings)
	if err != nil {
		return nil
	}
	f.Name = svc.Name
	return &f
}
