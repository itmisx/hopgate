package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/certs"
	"github.com/itmisx/hopgate/internal/config"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

const (
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// connect keeps a link to the given cluster until ctx is cancelled. It only
// returns an error if the configuration is unusable.
func (c *Cluster) connect(ctx context.Context, to config.Connect, d *dialer) error {
	log := c.log.With("peer", to.Name, "address", to.Address)
	token, fingerprint, ok := config.SplitToken(to.Token)
	if !ok { // joined with an old version
		return errors.New("不再支持未加密的连接，请在两侧移除此集群，然后使用新的加入令牌重新加入")
	}
	to.Token = token
	cc, err := newClient(to.Address, fingerprint)
	if err != nil {
		return fmt.Errorf("connect %q: %w", to.Name, err)
	}
	defer cc.Close()

	backoff := minBackoff
	for {
		start := time.Now()
		err := c.runLink(ctx, pb.NewTunnelClient(cc), to, d)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > maxBackoff {
			backoff = minBackoff
		}
		c.setDialError(d, plainError(err).Error())
		log.Warn("not connected", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
		cc.ResetConnectBackoff() // our own backoff is the only one that counts
	}
}

func newClient(address, fingerprint string) (*grpc.ClientConn, error) {
	return grpc.NewClient(address,
		grpc.WithTransportCredentials(credentials.NewTLS(certs.Pinned(fingerprint))),
		// Detects dead links and keeps NAT mappings alive.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: 20 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true,
		}),
	)
}

// plainError strips the gRPC decoration from an error.
func plainError(err error) error {
	if s, ok := status.FromError(err); ok && err != nil {
		return errors.New(s.Message())
	}
	return err
}

// runLink runs one control session. to.Token has no fingerprint any more.
func (c *Cluster) runLink(ctx context.Context, client pb.TunnelClient, to config.Connect, d *dialer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // also tears down this link's data streams
	ctx = metadata.AppendToOutgoingContext(ctx, metaCluster, c.cfg.Name, metaAuth, "Bearer "+to.Token)

	// Give up on peers that accept the call but never answer.
	timer := time.AfterFunc(registerTimeout, cancel)
	defer timer.Stop()

	ctl, err := client.Control(ctx)
	if err != nil {
		return err
	}
	var mu sync.Mutex // a stream allows only one concurrent sender
	send := func(m *pb.ControlMessage) {
		mu.Lock()
		defer mu.Unlock()
		_ = ctl.Send(m) // failures surface in Recv with the real reason
	}
	// What was announced last has to be the latest, so this looks only once it is
	// its turn.
	register := func() {
		mu.Lock()
		defer mu.Unlock()
		_ = ctl.Send(c.registerMsg(to.Name))
	}
	register()

	m, err := ctl.Recv()
	if err != nil {
		return err
	}
	timer.Stop()
	reg, err := c.checkRegister(m, to.Name)
	if err != nil {
		return err
	}
	reg.Services = nil // links are one-way
	l := newLink(cancel, nil)
	l.peer.Store(reg)
	defer c.addLink(linkKey{to.Name, false}, l)()
	c.setDialError(d, "")
	go func() {
		for {
			select {
			case <-l.changed:
				register()
			case <-ctx.Done():
				return
			}
		}
	}()
	c.log.Info("connected to peer", "peer", to.Name, "address", to.Address, "version", reg.Version)

	for {
		m, err := ctl.Recv()
		if err != nil {
			return err
		}
		if m.Msg == nil {
			c.log.Warn("ignoring a message that this version doesn't know", "peer", to.Name)
		}
		if r := m.GetManageRequest(); r != nil {
			go func() {
				reply := c.managedBy(ctx, to.Name, r)
				register() // the user looks at the list right after the reply
				send(&pb.ControlMessage{Msg: &pb.ControlMessage_ManageReply{ManageReply: reply}})
			}()
		}
		if o := m.GetOpenConn(); o != nil {
			go func() {
				if err := c.answer(ctx, client, to.Name, o); err != nil {
					c.log.Warn("cannot open service", "service", o.Service, "peer", to.Name, "err", err)
					send(&pb.ControlMessage{Msg: &pb.ControlMessage_OpenFailed{
						OpenFailed: &pb.OpenFailed{ConnId: o.ConnId, Error: err.Error(), Code: codeOf(err)},
					}})
				}
			}()
		}
	}
}

// answer serves an OpenConn: dial the local service, then bridge it to a new
// data stream until it closes.
func (c *Cluster) answer(ctx context.Context, client pb.TunnelClient, peer string, o *pb.OpenConn) error {
	if err := understood(o); err != nil {
		return err // it may be a restriction
	}
	opts := options{files: o.Files}
	if o.NoWrite {
		opts.deny |= access.Write
	}
	if o.NoDelete {
		opts.deny |= access.Delete
	}
	conn, err := c.dialLocal(WithActor(ctx, actorFrom(o.Actor)), peer, o.Service, opts)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx, metaConnID, o.ConnId))
	defer cancel()
	stream, err := client.Data(ctx)
	if err != nil {
		return err
	}
	bridgeClient(stream, conn)
	return nil
}
