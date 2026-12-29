package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/itmisx/hopgate/internal/config"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

// newer adds a field that this version doesn't know.
func newer(m proto.Message) {
	m.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 999, protowire.VarintType), 1))
}

// buffer is a log that may be read while it is written.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func joinedPair(t *testing.T) (root, leaf *Cluster) {
	t.Helper()
	root, leaf, to := pair(t)
	to.Token, _ = root.NewJoinToken()
	to.AllowManage = true
	if _, err := leaf.Join(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return online(root, "leaf") && online(leaf, "root") })
	return root, leaf
}

// What an older cluster does not know must not get lost, as it may be a
// restriction.
func TestNewerRequests(t *testing.T) {
	t.Parallel()
	_, leaf := joinedPair(t)
	if err := leaf.AddService(config.Service{Name: "hi", Type: "ssh", Target: greeter(t, "one")}); err != nil {
		t.Fatal(err)
	}
	open := &pb.OpenConn{ConnId: "x", Service: "hi"}
	newer(open)
	if err := leaf.answer(context.Background(), nil, "root", open); err != errUnsupported {
		t.Errorf("opened: %v", err)
	}

	form := `{"name":"w","type":"web","target":"http://a"`
	add := func(form string, change func(proto.Message)) pb.ErrorCode {
		r := &pb.ManageRequest{Id: "1", Action: pb.ManageAction_MANAGE_ACTION_ADD, Service: "w", Form: []byte(form)}
		change(r)
		return leaf.managedBy(context.Background(), "root", r).Code
	}
	if code := add(form+`,"deniedUsers":["bob"]}`, func(proto.Message) {}); code != pb.ErrorCode_ERROR_CODE_UNSUPPORTED {
		t.Errorf("newer form: %v", code)
	}
	if code := add(form+"}", newer); code != pb.ErrorCode_ERROR_CODE_UNSUPPORTED {
		t.Errorf("newer request: %v", code)
	}
	if len(leaf.ManagedServices()) != 1 {
		t.Error("added anyway")
	}
	if code := add(form+"}", func(proto.Message) {}); code != 0 {
		t.Errorf("same version: %v", code)
	}
}

func TestNewerServices(t *testing.T) {
	t.Parallel()
	root, leaf := joinedPair(t)
	if err := leaf.AddService(config.Service{Name: "hi", Type: "ssh", Target: greeter(t, "one")}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return root.Service("leaf", "hi") != nil })
	announced := root.link("leaf").peer.Load()
	try := func(change func(*pb.Service)) (*pb.Service, error) {
		r := proto.Clone(announced).(*pb.Register)
		change(r.Services[0])
		root.link("leaf").peer.Store(r)
		conn, err := root.Dial(context.Background(), "leaf", "hi")
		if err == nil {
			conn.Close()
		}
		return r.Services[0], err
	}
	if svc, err := try(func(s *pb.Service) { s.Requires = []string{featureRestrict} }); err != nil || !Editable(svc) || root.Settings("leaf", svc) == nil {
		t.Errorf("known: %v", err)
	}
	if _, err := try(func(s *pb.Service) { s.Requires = []string{featureRestrict, "denied-users"} }); err != ErrOutdated {
		t.Errorf("unknown requirement: %v", err)
	}
	if _, err := try(func(s *pb.Service) { s.Type = 99 }); err != ErrOutdated {
		t.Errorf("unknown type: %v", err)
	}
	// It can be used, but an edit would drop the setting.
	svc, err := try(func(s *pb.Service) { s.Settings = []byte(`{"name":"hi","type":"ssh","jumpHost":"a"}`) })
	if err != nil || Editable(svc) || root.Settings("leaf", svc) != nil {
		t.Errorf("unknown setting: %v", err)
	}
}

// One odd service must not take the others away.
func TestOddService(t *testing.T) {
	t.Parallel()
	c := start(t, &config.Config{Name: "c", Listen: &config.Listener{Address: "127.0.0.1:0"}, Peers: []config.Peer{{Name: "a", Token: tok}}})
	r, err := c.checkRegister(&pb.ControlMessage{Msg: &pb.ControlMessage_Register{Register: &pb.Register{Cluster: "a", Services: []*pb.Service{
		{Name: "one"}, {Name: "New_Name"}, {Name: "one", Target: "again"}, {Name: "bad-host", HostHeader: "a\r\nb"}, {Name: "two"},
	}}}}, "a")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range r.Services {
		names = append(names, s.Name+s.Target)
	}
	if !slices.Equal(names, []string{"one", "two"}) {
		t.Errorf("%q", names)
	}
}

func TestErrorCodes(t *testing.T) {
	t.Parallel()
	root, leaf := joinedPair(t)
	eventually(t, func() bool { return linkOf(root, "leaf").AllowManage })
	manage := func(action pb.ManageAction, name string) error {
		_, err := root.Manage(context.Background(), "leaf", ServiceChange{Action: action, Form: Form{Name: name, Type: "web", Target: "http://a"}})
		return err
	}
	if err := manage(pb.ManageAction_MANAGE_ACTION_REMOVE, "nope"); err != ErrNotFound {
		t.Errorf("%v", err)
	}
	if err := errors.Join(manage(pb.ManageAction_MANAGE_ACTION_ADD, "w")); err != nil {
		t.Fatal(err)
	}
	if err := manage(pb.ManageAction_MANAGE_ACTION_ADD, "w"); err != ErrExists {
		t.Errorf("%v", err)
	}
	if err := manage(99, "w"); err != errUnsupported {
		t.Errorf("%v", err)
	}
	if err := leaf.RemoveService("w"); err != nil {
		t.Fatal(err)
	}
	if _, err := root.link("leaf").open(context.Background(), "w", options{}); err != ErrNotFound {
		t.Errorf("%v", err)
	}
	// A newer peer may have codes of its own.
	if err := errorOf(99, "text"); err.Error() != "text" {
		t.Errorf("%v", err)
	}
}

// The owner of a service gets to know who uses it, and both the other's version.
func TestActor(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)
	var log buffer
	leaf.log = slog.New(slog.NewTextHandler(&log, nil))
	root.cfg.Version, leaf.cfg.Version = "v2", "v1"
	to.Token, _ = root.NewJoinToken()
	if _, err := leaf.Join(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	version := func(c *Cluster, name string) string {
		for _, s := range c.Clusters() {
			if s.Name == name {
				return s.Version
			}
		}
		return ""
	}
	eventually(t, func() bool { return version(root, "leaf") == "v1" && version(leaf, "root") == "v2" })
	if err := leaf.AddService(config.Service{Name: "hi", Type: "ssh", Target: greeter(t, "one")}); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"amy", "amy", "bob", strings.Repeat("x", 1000)} {
		conn, err := root.Dial(WithActor(context.Background(), Actor{user, "1.2.3.4"}), "leaf", "hi")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, conn)
		conn.Close()
	}
	got := log.String()
	for _, user := range []string{"amy", "bob"} {
		if n := strings.Count(got, `msg="service used" service=hi from_cluster=root user=`+user+" address=1.2.3.4"); n != 1 {
			t.Errorf("%s: %d lines in\n%s", user, n, got)
		}
	}
	if strings.Contains(got, strings.Repeat("x", 201)) {
		t.Error("the name is not limited")
	}
}
