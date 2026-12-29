package web

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/itmisx/hopgate/internal/access"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// permission is something a role allows. Which services it applies to is up to
// their allowed roles.
type permission string

const (
	webUse permission = "web.use"

	terminalOpen   permission = "terminal.open" // and run commands that only show something
	terminalWrite  permission = "terminal.write"
	terminalDelete permission = "terminal.delete"

	filesRead   permission = "files.read"
	filesWrite  permission = "files.write"
	filesDelete permission = "files.delete"

	sqlRead   permission = "sql.read"
	sqlWrite  permission = "sql.write"
	sqlDelete permission = "sql.delete"

	k8sRead    permission = "k8s.read"
	k8sSecrets permission = "k8s.secrets"
	k8sWrite   permission = "k8s.write"
	k8sDelete  permission = "k8s.delete"

	servicesManage permission = "services.manage"
	clustersManage permission = "clusters.manage"
	recordingsView permission = "recordings.view" // of everybody; one's own are always visible
	auditView      permission = "audit.view"

	// adminOnly is what no role but the built-in one allows. Managing users and
	// roles would lead to all other permissions.
	adminOnly permission = ""
)

// permissions are all there are, with names for messages and the log. The first
// of a kind is needed for the others.
var permissions = []struct {
	id   permission
	name string
}{
	{webUse, "访问 Web 服务"},
	{terminalOpen, "终端：连接与查看"}, {terminalWrite, "终端：执行修改类命令"}, {terminalDelete, "终端：执行删除类命令"},
	{filesRead, "文件：浏览与下载"}, {filesWrite, "文件：上传与新建"}, {filesDelete, "文件：删除"},
	{sqlRead, "SQL：查询数据"}, {sqlWrite, "SQL：修改数据"}, {sqlDelete, "SQL：删除数据"},
	{k8sRead, "K8s：查看资源"}, {k8sSecrets, "K8s：访问 Secret"}, {k8sWrite, "K8s：修改资源"}, {k8sDelete, "K8s：删除资源"},
	{servicesManage, "管理服务"}, {clustersManage, "管理集群"}, {recordingsView, "查看全部会话录像"}, {auditView, "查看操作日志"},
}

func (p permission) kind() string {
	k, _, _ := strings.Cut(string(p), ".")
	return k
}

func (p permission) String() string {
	for _, d := range permissions {
		if d.id == p {
			return d.name
		}
	}
	return string(p)
}

// usage is what everybody could do before there were permissions. It still
// applies to roles from then.
var usage = func() (out []permission) {
	for _, d := range permissions {
		if !slices.Contains([]permission{servicesManage, clustersManage, recordingsView, auditView}, d.id) {
			out = append(out, d.id)
		}
	}
	return out
}()

// defaultRole says what users without any role may do.
const defaultRole = "viewer"

// builtinRoles are there from the start. They cannot be deleted, but changed.
var builtinRoles = []role{
	{Name: "editor", Description: "使用并修改各类服务，可管理服务，不含删除类操作", Permissions: []permission{
		webUse, terminalOpen, terminalWrite, filesRead, filesWrite, sqlRead, sqlWrite, k8sRead, k8sWrite, servicesManage,
	}},
	{Name: defaultRole, Description: "仅查看，不可修改", Permissions: []permission{webUse, filesRead, sqlRead, k8sRead}},
}

func isBuiltin(name string) bool {
	return slices.ContainsFunc(builtinRoles, func(r role) bool { return r.Name == name })
}

// allows returns the permissions of a role.
func (r *role) allows() []permission {
	if r.Permissions == nil {
		return usage
	}
	return r.Permissions
}

// checkPermissions sorts them, adds those that others need and leaves out what
// does not exist.
func checkPermissions(in []permission) ([]permission, error) {
	out := []permission{}
	first := map[string]permission{}
	for _, d := range permissions {
		k := d.id.kind()
		if first[k] == "" {
			first[k] = d.id
		}
		needed := first[k] == d.id && slices.Contains([]string{"terminal", "files", "sql", "k8s"}, k) &&
			slices.ContainsFunc(in, func(p permission) bool { return p.kind() == k })
		if needed || slices.Contains(in, d.id) {
			out = append(out, d.id)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("请至少选择一项权限")
	}
	return out, nil
}

func describePermissions(l []permission) string {
	names := make([]string, len(l))
	for i, p := range l {
		names[i] = p.String()
	}
	return strings.Join(names, "、")
}

// permissions of a user are those of all their roles together. Roles from
// single sign-on count only if they are mapped, here and for allowed roles:
// whoever names roles there might not know what the same name means here.
func (st *userState) permissions(u *user) []permission {
	roles := u.allRoles()
	if len(roles) == 0 {
		roles = []string{defaultRole}
	}
	var out []permission
	for _, r := range st.Roles {
		if slices.Contains(roles, r.Name) {
			out = append(out, r.allows()...)
		}
	}
	return out
}

func (s *session) can(p permission) bool {
	return s.admin || p != adminOnly && slices.Contains(s.permissions, p)
}

// denied is what the session must not do in terminals or databases.
func (s *session) denied(write, remove permission) (deny access.Level) {
	if !s.can(write) {
		deny |= access.Write
	}
	if !s.can(remove) {
		deny |= access.Delete
	}
	return deny
}

// mayUse tells whether a service is meant for this user, and whether they may
// do anything with it. Allowed roles do not limit administrators: they could
// change those anyway.
func (s *session) mayUse(svc *pb.Service) bool {
	return s.isFor(svc) && s.canUse(svc)
}

func (s *session) isFor(svc *pb.Service) bool {
	return s.admin || len(svc.AllowedRoles) == 0 ||
		slices.ContainsFunc(s.roles, func(r string) bool { return r != adminRole && slices.Contains(svc.AllowedRoles, r) })
}

func (s *session) canUse(svc *pb.Service) bool {
	switch serviceType(svc) {
	case "web":
		return s.can(webUse)
	case "terminal":
		return s.can(terminalOpen) || s.can(filesRead)
	case "mysql", "postgres":
		return s.can(sqlRead)
	case "k8s":
		return s.can(k8sRead)
	}
	return s.admin // unknown, from a newer cluster
}

// errNo is the answer to somebody who lacks a permission.
func errNo(p permission) error {
	if p == adminOnly {
		return errors.New("仅 admin 角色可执行此操作")
	}
	return errors.New("当前账号无“" + p.String() + "”权限")
}

// permitted returns the session of a request if it has a permission, and
// answers the request otherwise.
func (s *Server) permitted(w http.ResponseWriter, r *http.Request, p permission) *session {
	sess := s.session(r)
	if sess == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	if !sess.can(p) {
		http.Error(w, errNo(p).Error(), http.StatusForbidden)
		return nil
	}
	return sess
}

// handleRoleNames is for those who may choose who can use a service, but not
// see the users.
func (s *Server) handleRoleNames(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, servicesManage) == nil {
		return
	}
	st, err := s.users.read()
	if err != nil {
		s.internalError(w, err)
		return
	}
	type named struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	out := []named{}
	for _, x := range st.Roles {
		out = append(out, named{Name: x.Name, Description: x.Description})
	}
	writeJSON(w, http.StatusOK, out)
}
