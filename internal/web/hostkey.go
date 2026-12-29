package web

import (
	"net/http"

	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/cluster"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// hostKeyID is under which name we remember the host key of an SSH service that
// asks users for their login. The keys of the others are kept by the cluster
// that logs in.
func (s *Server) hostKeyID(clusterName string, svc *pb.Service) string {
	if old := oldHostKeyID(clusterName, svc); s.hostKeys.Get(old) != "" {
		return old
	}
	return newHostKeyID(clusterName, svc)
}

func newHostKeyID(clusterName string, svc *pb.Service) string {
	return oldHostKeyID(clusterName, svc) + " " + svc.Target
}

// oldHostKeyID is from before the address was part of it.
func oldHostKeyID(clusterName string, svc *pb.Service) string {
	return serviceHostKeys(clusterName, svc.Name)
}

// serviceHostKeys is what all ids of a service start with.
func serviceHostKeys(clusterName, name string) string { return clusterName + "/" + name }

// upgradeHostKey adds the address to an entry that turned out to be right.
func (s *Server) upgradeHostKey(clusterName string, svc *pb.Service, key ssh.PublicKey) error {
	old := oldHostKeyID(clusterName, svc)
	if s.hostKeys.Get(old) == "" {
		return nil
	}
	if err := s.hostKeys.Set(newHostKeyID(clusterName, svc), key); err != nil {
		return err
	}
	return s.hostKeys.Delete(old)
}

func (s *Server) hasHostKey(clusterName string, svc *pb.Service) bool {
	if svc.Type == pb.ServiceType_SERVICE_TYPE_SSH {
		return s.hostKeys.Get(s.hostKeyID(clusterName, svc)) != ""
	}
	if clusterName != s.cluster.Name() {
		return svc.HostKey // whether there is one, only its cluster knows
	}
	return s.cluster.HasHostKey(svc.Name)
}

// resetHostKey forgets the host key of a service, after its server was
// reinstalled for example.
func (s *Server) resetHostKey(r *http.Request, _ struct{}, e *auditEvent) (any, error) {
	clusterName := r.PathValue("cluster")
	svc := s.cluster.Service(clusterName, r.PathValue("service"))
	e.Cluster, e.Service, e.Type = clusterName, r.PathValue("service"), serviceType(svc)
	if svc == nil {
		return nil, cluster.ErrNotFound
	}
	if sess := s.session(r); sess == nil || !sess.isFor(svc) {
		return nil, errNotFor
	}
	if !s.hasHostKey(clusterName, svc) {
		return nil, cluster.ErrNotFound
	}
	if svc.Type == pb.ServiceType_SERVICE_TYPE_SSH {
		return nil, s.hostKeys.Delete(s.hostKeyID(clusterName, svc))
	}
	return s.manageService(r, pb.ManageAction_MANAGE_ACTION_RESET_HOST_KEY, cluster.Form{Name: svc.Name}, e)
}
