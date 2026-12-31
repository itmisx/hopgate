package web

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// manage wraps requests that change this cluster's services and connections.
// What f returns is sent as JSON; its errors are shown to the user.
// The user needs a permission. If f succeeds, action goes to the audit log, together with what f adds to e.
func manage[T any](s *Server, needed permission, action string, f func(r *http.Request, in T, e *auditEvent) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if !s.readPost(w, r, &in) {
			return
		}
		sess := s.permitted(w, r, needed)
		if sess == nil {
			return
		}
		e := auditEvent{Action: action, Cluster: s.cluster.Name()}
		out, err := f(r, in, &e)
		log := s.log.With("user", sess.user, "remote", clientIP(r), "request", r.Method+" "+r.URL.Path)
		if err != nil {
			log.Warn("request failed", "err", err)
			if e.Action != "" && errors.Is(err, cluster.ErrNoAnswer) { // it may have been done
				e.Failed, e.Result = true, err.Error()
				s.note(r, sess, e)
			}
			code := http.StatusBadRequest
			if errors.Is(err, cluster.ErrNotFound) {
				code = http.StatusNotFound
			}
			http.Error(w, err.Error(), code)
			return
		}
		log.Info("request done")
		if e.Action != "" {
			s.note(r, sess, e)
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) manageRoutes(mux *http.ServeMux) {
	// Without ?cluster= these are about this cluster.
	service := func(audit string, action pb.ManageAction) http.HandlerFunc {
		return manage(s, servicesManage, audit, func(r *http.Request, in struct {
			cluster.Form
			Confirm proof `json:"confirm"` // only for some
		}, e *auditEvent) (any, error) {
			if name := r.PathValue("name"); name != "" {
				in.Name = name
			}
			if c := r.URL.Query().Get("cluster"); c != "" {
				e.Cluster = c
			}
			switch action {
			case pb.ManageAction_MANAGE_ACTION_ADD, pb.ManageAction_MANAGE_ACTION_EDIT:
				if sess := s.session(r); in.Type == config.TypeShell && e.Cluster == s.cluster.Name() && sess != nil && sess.admin {
					e.Service, e.Type = in.Name, "terminal"
					if err := s.confirm(r, sess, in.Confirm.Password, in.Confirm.Code, *e); err != nil {
						return nil, err
					}
				}
			case pb.ManageAction_MANAGE_ACTION_TEST, pb.ManageAction_MANAGE_ACTION_TEST_EDIT:
				if in.Type == config.TypeWeb && strings.TrimSpace(in.HostHeader) == "" {
					// What the proxy is going to send.
					in.HostHeader = r.Host
					if s.subs {
						in.HostHeader = s.serviceURL(e.Cluster, in.Name).Host
					}
				}
			}
			return s.manageService(r, action, in.Form, e)
		})
	}
	mux.HandleFunc("POST /api/services", service(auditServiceAdd, pb.ManageAction_MANAGE_ACTION_ADD))
	mux.HandleFunc("PUT /api/services/{name}", service(auditServiceEdit, pb.ManageAction_MANAGE_ACTION_EDIT))
	mux.HandleFunc("DELETE /api/services/{name}", service(auditServiceRemove, pb.ManageAction_MANAGE_ACTION_REMOVE))
	mux.HandleFunc("POST /api/services/test", service("", pb.ManageAction_MANAGE_ACTION_TEST))
	mux.HandleFunc("POST /api/services/{name}/test", service("", pb.ManageAction_MANAGE_ACTION_TEST_EDIT))

	mux.HandleFunc("DELETE /api/host-keys/{cluster}/{service}", manage(s, servicesManage, auditHostKey, s.resetHostKey))

	// Opening this cluster to another one is for administrators only.
	mux.HandleFunc("POST /api/join-tokens", manage(s, clustersManage, auditJoinToken, s.newJoinToken))
	mux.HandleFunc("POST /api/clusters", manage(s, adminOnly, auditJoin, s.joinCluster))
	mux.HandleFunc("PUT /api/clusters/{name}/{direction}", manage(s, clustersManage, auditLinkOff, func(r *http.Request, in struct {
		proof
		Enabled, AllowManage *bool
	}, e *auditEvent) (any, error) {
		inbound, err := isInbound(r)
		if err != nil {
			return nil, err
		}
		e.Cluster = r.PathValue("name")
		// Another cluster can use all of our services, whoever they are for.
		opens := !inbound && (in.Enabled != nil && *in.Enabled || in.AllowManage != nil && *in.AllowManage)
		sess := s.session(r)
		if opens && (sess == nil || !sess.admin) {
			return nil, errNo(adminOnly)
		}
		manages := in.AllowManage != nil && in.Enabled == nil && !inbound
		switch {
		case manages && *in.AllowManage:
			e.Action = auditManageOn
		case manages:
			e.Action = auditManageOff
		case in.Enabled == nil || in.AllowManage != nil:
			return nil, errors.New("bad request")
		case *in.Enabled:
			e.Action = auditLinkOn
		}
		if opens {
			if err := s.confirm(r, sess, in.Password, in.Code, *e); err != nil {
				return nil, err
			}
		}
		if manages {
			return nil, s.cluster.SetAllowManage(e.Cluster, *in.AllowManage)
		}
		return nil, s.cluster.SetLinkEnabled(e.Cluster, inbound, *in.Enabled)
	}))
	mux.HandleFunc("DELETE /api/clusters/{name}/{direction}", manage(s, clustersManage, auditLinkRemove, func(r *http.Request, _ struct{}, e *auditEvent) (any, error) {
		inbound, err := isInbound(r)
		if err != nil {
			return nil, err
		}
		e.Cluster = r.PathValue("name")
		if err := s.cluster.RemoveLink(e.Cluster, inbound); err != nil {
			return nil, err
		}
		if inbound {
			s.forgetHostKeys(s.hostKeys.DeleteFunc(func(id string) bool { return strings.HasPrefix(id, e.Cluster+"/") }))
		}
		return nil, nil
	}))
}

// manageService changes a service of this cluster or one that lets us.
func (s *Server) manageService(r *http.Request, action pb.ManageAction, form cluster.Form, e *auditEvent) (any, error) {
	e.Service = form.Name
	sess := s.session(r)
	if sess == nil {
		return nil, errors.New("登录已过期")
	}
	if err := s.checkRoles(sess, action, e.Cluster, form); err != nil {
		return nil, err
	}
	done, err := s.cluster.Manage(r.Context(), e.Cluster, cluster.ServiceChange{
		Action: action, Form: form, Actor: cluster.Actor{User: sess.user, Address: clientIP(r)}, Limited: !sess.admin,
	})
	e.Type, e.Detail = done.Type, done.Detail
	if err == nil && action == pb.ManageAction_MANAGE_ACTION_REMOVE {
		s.forgetHostKeys(s.hostKeys.DeleteService(serviceHostKeys(e.Cluster, form.Name)))
	}
	return map[string]string{"message": done.Message}, err
}

// checkRoles keeps users who manage services but are no administrators from
// opening services that are not for them, which would make the allowed roles
// worth nothing.
func (s *Server) checkRoles(sess *session, action pb.ManageAction, clusterName string, form cluster.Form) error {
	if sess.admin {
		return nil
	}
	switch action { // without a service yet
	case pb.ManageAction_MANAGE_ACTION_ADD:
		if !sess.isFor(&pb.Service{AllowedRoles: form.AllowedRoles}) {
			return errors.New("允许的角色须包含当前账号的角色，否则添加后无法管理该服务")
		}
		return nil
	case pb.ManageAction_MANAGE_ACTION_TEST:
		return nil
	}
	svc := s.cluster.Service(clusterName, form.Name)
	if svc == nil {
		return nil
	}
	if !sess.isFor(svc) {
		return errNotFor
	}
	if action == pb.ManageAction_MANAGE_ACTION_EDIT && !sameRoles(form.AllowedRoles, svc.AllowedRoles) {
		return errors.New("仅 admin 角色可修改服务允许的角色")
	}
	return nil
}

var errNotFor = errors.New("该服务未对当前账号的角色开放，仅 admin 角色可管理")

func sameRoles(a, b []string) bool {
	sorted := func(l []string) []string { return slices.Compact(slices.Sorted(slices.Values(l))) }
	return slices.Equal(sorted(a), sorted(b))
}

// forgetHostKeys is about keys of services that are gone, which do no harm.
func (s *Server) forgetHostKeys(err error) {
	if err != nil {
		s.log.Warn("cannot remove host keys that are no longer needed", "err", err)
	}
}

// noteManaged logs what administrators of another cluster did to our services.
func (s *Server) noteManaged(peer string, c cluster.ServiceChange, done cluster.Done) {
	action := map[pb.ManageAction]string{
		pb.ManageAction_MANAGE_ACTION_ADD: auditServiceAdd, pb.ManageAction_MANAGE_ACTION_EDIT: auditServiceEdit,
		pb.ManageAction_MANAGE_ACTION_REMOVE: auditServiceRemove, pb.ManageAction_MANAGE_ACTION_RESET_HOST_KEY: auditHostKey,
	}[c.Action]
	if action == "" {
		return
	}
	if c.Action == pb.ManageAction_MANAGE_ACTION_REMOVE {
		s.forgetHostKeys(s.hostKeys.DeleteService(serviceHostKeys(s.cluster.Name(), c.Form.Name)))
	}
	s.audit.add(auditEvent{
		User: c.Actor.User + "@" + peer, Account: "cluster:" + peer, Remote: c.Actor.Address,
		Action: action, Cluster: s.cluster.Name(), Service: c.Form.Name, Type: done.Type, Detail: done.Detail,
	})
}

func isInbound(r *http.Request) (bool, error) {
	switch r.PathValue("direction") {
	case "in":
		return true, nil
	case "out":
		return false, nil
	}
	return false, cluster.ErrNotFound
}

// newJoinToken lets another cluster join. The address is only a suggestion, as
// we cannot know what is in front of us.
func (s *Server) newJoinToken(*http.Request, struct{}, *auditEvent) (any, error) {
	if s.listen == nil {
		return nil, errors.New("本集群未启用接入端口，请在配置文件中添加 listen 配置项并重启服务")
	}
	_, p, _ := net.SplitHostPort(s.listen.Address)
	token, expires := s.cluster.NewJoinToken()
	return struct {
		Address string    `json:"address"`
		Token   string    `json:"token"`
		Expires time.Time `json:"expires"`
	}{net.JoinHostPort(s.public.Hostname(), p), token, expires}, nil
}

func (s *Server) joinCluster(r *http.Request, in struct {
	proof
	Address, Token string
	AllowManage    bool
}, e *auditEvent) (any, error) {
	addr := strings.TrimSpace(in.Address)
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
		addr = u.Host
	}
	if h, p, err := net.SplitHostPort(addr); err != nil || h == "" || p == "" {
		return nil, errors.New("地址格式应为 主机:端口，如 tunnel.example.com:7000")
	}
	sess := s.session(r)
	if sess == nil {
		return nil, errors.New("登录已过期")
	}
	e.Detail = addr
	if err := s.confirm(r, sess, in.Password, in.Code, *e); err != nil {
		return nil, err
	}
	name, err := s.cluster.Join(r.Context(), config.Connect{
		Address: addr, Token: in.Token, AllowManage: in.AllowManage,
	})
	e.Cluster, e.Detail = name, addr
	if in.AllowManage {
		e.Detail += "，授权目标集群管理服务"
	}
	return map[string]string{"name": name}, err
}
