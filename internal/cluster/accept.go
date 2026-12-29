package cluster

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/itmisx/hopgate/internal/access"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// NewGRPCServer returns the server that accepts links from other clusters. They
// are always encrypted.
func (c *Cluster) NewGRPCServer() *grpc.Server {
	gs := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(c.tls)),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	pb.RegisterTunnelServer(gs, &acceptor{cluster: c, pending: map[string]*pending{}})
	return gs
}

type acceptor struct {
	pb.UnimplementedTunnelServer
	cluster *Cluster

	mu      sync.Mutex
	pending map[string]*pending // OpenConns waiting for their data stream
}

type inbound struct {
	ctx context.Context
	out chan *pb.ControlMessage

	mu      sync.Mutex
	replies map[string]chan *pb.ManageReply // buffered, by id of the request
}

// manage sends a request and waits for the reply.
func (in *inbound) manage(ctx context.Context, r *pb.ManageRequest) (*pb.ManageReply, error) {
	reply := make(chan *pb.ManageReply, 1)
	in.mu.Lock()
	in.replies[r.Id] = reply
	in.mu.Unlock()
	defer func() {
		in.mu.Lock()
		delete(in.replies, r.Id)
		in.mu.Unlock()
	}()
	select {
	case in.out <- &pb.ControlMessage{Msg: &pb.ControlMessage_ManageRequest{ManageRequest: r}}:
	case <-in.ctx.Done():
		return nil, errors.New("与目标集群的连接已断开")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case m := <-reply:
		return m, nil
	case <-in.ctx.Done():
	case <-ctx.Done():
	}
	return nil, ErrNoAnswer
}

func (in *inbound) answer(m *pb.ManageReply) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if reply := in.replies[m.Id]; reply != nil {
		delete(in.replies, m.Id) // so that there is room for the only one
		reply <- m
	}
}

type pending struct {
	peer   string
	in     *inbound
	result chan openResult // buffered, receives exactly one value
}

type openResult struct {
	conn net.Conn
	err  error
}

func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

func (a *acceptor) authenticate(ctx context.Context) (string, metadata.MD, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	name := first(md, metaCluster)
	token, _ := strings.CutPrefix(first(md, metaAuth), "Bearer ")
	if err := a.cluster.checkPeer(name, token); err != nil {
		return "", nil, err
	}
	return name, md, nil
}

func (a *acceptor) Join(ctx context.Context, r *pb.JoinRequest) (*pb.JoinResponse, error) {
	credential, err := a.cluster.admit(r.Cluster, r.Token)
	if err != nil {
		a.cluster.log.Warn("rejected join", "cluster", clip(r.Cluster), "err", err)
		return nil, err
	}
	return &pb.JoinResponse{Cluster: a.cluster.cfg.Name, Credential: credential}, nil
}

func (a *acceptor) Control(stream pb.Tunnel_ControlServer) error {
	peer, _, err := a.authenticate(stream.Context())
	if err != nil {
		a.cluster.log.Warn("rejected link", "err", err)
		return err
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	// Recv cannot be interrupted, so it runs on its own and ends together with
	// the handler.
	in := &inbound{ctx: ctx, out: make(chan *pb.ControlMessage), replies: map[string]chan *pb.ManageReply{}}
	l := newLink(cancel, func(ctx context.Context, service string, o options) (net.Conn, error) {
		return a.open(ctx, in, peer, service, o)
	})
	l.manage = in.manage
	registered := make(chan error, 1)
	go func() {
		defer cancel()
		for first := true; ; first = false {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			if first || m.GetRegister() != nil {
				reg, err := a.cluster.checkRegister(m, peer)
				if err == nil {
					l.peer.Store(reg)
				}
				if first {
					registered <- err
				} else if err != nil {
					a.cluster.log.Warn("ignoring invalid Register", "peer", peer, "err", err)
				}
			} else if r := m.GetManageReply(); r != nil {
				in.answer(r)
			} else if f := m.GetOpenFailed(); f != nil {
				if p := a.take(f.ConnId, peer); p != nil {
					p.result <- openResult{err: errorOf(f.Code, f.Error)}
				}
			} else {
				a.cluster.log.Warn("ignoring a message that this version doesn't know", "peer", peer)
			}
		}
	}()

	select {
	case err := <-registered:
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	case <-time.After(registerTimeout):
		return status.Error(codes.DeadlineExceeded, "no Register received")
	case <-ctx.Done():
		return ctx.Err()
	}
	// Only a name: links are one-way, a peer learns nothing about our services.
	if err := stream.Send(&pb.ControlMessage{Msg: &pb.ControlMessage_Register{Register: &pb.Register{
		Cluster: a.cluster.cfg.Name, Version: a.cluster.cfg.Version, Features: features,
	}}}); err != nil {
		return err
	}

	remove := a.cluster.addLink(linkKey{peer, true}, l)
	a.cluster.log.Info("peer connected to us", "peer", peer, "services", len(l.peer.Load().Services), "version", l.peer.Load().Version)
	defer func() {
		remove()
		a.cluster.log.Info("peer disconnected", "peer", peer)
	}()
	// The peer may have been removed before the link could be found and cut.
	if _, _, err := a.authenticate(ctx); err != nil {
		return err
	}

	for {
		select {
		case m := <-in.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		case <-ctx.Done():
			return status.Error(codes.Aborted, "link closed")
		}
	}
}

// open asks the peer to dial back with a data stream for the service.
func (a *acceptor) open(ctx context.Context, in *inbound, peer, service string, o options) (net.Conn, error) {
	id := newID()
	p := &pending{peer: peer, in: in, result: make(chan openResult, 1)}
	a.mu.Lock()
	a.pending[id] = p
	a.mu.Unlock()

	abort := func(err error) (net.Conn, error) {
		if a.take(id, peer) == nil {
			// The answer won the race; don't leak its connection.
			if r := <-p.result; r.conn != nil {
				r.conn.Close()
			}
		}
		return nil, err
	}
	errGone := errors.New("cluster disconnected")
	msg := &pb.ControlMessage{Msg: &pb.ControlMessage_OpenConn{OpenConn: &pb.OpenConn{
		ConnId: id, Service: service, Files: o.files, NoWrite: o.deny&access.Write != 0, NoDelete: o.deny&access.Delete != 0,
		Actor: ActorOf(ctx).proto(),
	}}}
	select {
	case in.out <- msg:
	case <-in.ctx.Done():
		return abort(errGone)
	case <-ctx.Done():
		return abort(ctx.Err())
	}
	select {
	case r := <-p.result:
		return r.conn, r.err
	case <-in.ctx.Done():
		return abort(errGone)
	case <-ctx.Done():
		return abort(ctx.Err())
	}
}

// take claims a pending open. Only the peer it was sent to may answer it.
func (a *acceptor) take(id, peer string) *pending {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.pending[id]
	if p == nil || p.peer != peer {
		return nil
	}
	delete(a.pending, id)
	return p
}

func (a *acceptor) Data(stream pb.Tunnel_DataServer) error {
	peer, md, err := a.authenticate(stream.Context())
	if err != nil {
		return err
	}

	p := a.take(first(md, metaConnID), peer)
	if p == nil {
		return status.Error(codes.NotFound, "unknown or expired connection id")
	}
	ours, theirs := net.Pipe()
	defer context.AfterFunc(p.in.ctx, func() { ours.Close() })()
	p.result <- openResult{conn: theirs}
	bridgeServer(stream, ours)
	return nil
}
