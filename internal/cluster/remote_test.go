package cluster

import (
	"context"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/itmisx/hopgate/internal/access"
	"github.com/itmisx/hopgate/internal/config"
	pb "github.com/itmisx/hopgate/internal/tunnelpb"
)

func TestManagePeer(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)
	to.Token, _ = root.NewJoinToken()
	if _, err := leaf.Join(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var logged []string
	leaf.OnManaged(func(peer string, ch ServiceChange, done Done) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, peer+" "+ch.Actor.User+" "+ch.Actor.Address+" "+ch.Form.Name+" "+done.Type+" "+done.Detail)
	})
	eventually(t, func() bool { return online(root, "leaf") && online(leaf, "root") })
	if err := leaf.AddService(config.Service{Name: "sh", Type: "shell"}); err != nil {
		t.Fatal(err)
	}
	const (
		add, edit, remove = pb.ManageAction_MANAGE_ACTION_ADD, pb.ManageAction_MANAGE_ACTION_EDIT, pb.ManageAction_MANAGE_ACTION_REMOVE
		test, testEdit    = pb.ManageAction_MANAGE_ACTION_TEST, pb.ManageAction_MANAGE_ACTION_TEST_EDIT
	)
	do := func(want string, action pb.ManageAction, f Form) Done {
		t.Helper()
		done, err := root.Manage(context.Background(), "leaf", ServiceChange{Action: action, Form: f, Actor: Actor{"amy", "1.2.3.4"}})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%v %s: %v, want %q", action, f.Name, err, want)
		}
		return done
	}
	box := Form{Name: "box", Type: "ssh", Target: "host:22", Auth: authPassword, Username: "root", Password: "s3cret"}

	do("未授权", add, box)
	// The leaf decides, even if the root thinks it may.
	root.link("leaf").peer.Store(&pb.Register{Manageable: true})
	do("未授权", add, box)

	if err := leaf.SetAllowManage("root", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return linkOf(root, "leaf").AllowManage && linkOf(leaf, "root").AllowManage })
	do("", add, box)
	svc := root.Service("leaf", "box") // at once, without waiting
	if svc == nil || !svc.HostKey || strings.Contains(string(svc.Settings), "s3cret") {
		t.Fatalf("%v", svc)
	}
	if f := root.Settings("leaf", svc); f == nil || f.Target != "host:22" || f.Username != "root" || f.Auth != authPassword {
		t.Errorf("%+v", f)
	}
	do("已存在", add, box)

	// A saved password stays where it was meant for.
	box.Password = ""
	box.AllowedRoles = []string{"ops"}
	do("", edit, box)
	if s := leaf.ManagedServices()["box"]; s.Password != "s3cret" || len(s.AllowedRoles) != 1 {
		t.Errorf("%+v", s)
	}
	evil := box
	evil.Target = "evil:22"
	do("请填写密码", edit, evil)
	do("请填写密码", testEdit, evil)

	// Nothing that runs as the leaf itself.
	if f := root.Settings("leaf", root.Service("leaf", "sh")); f != nil {
		t.Errorf("%+v", f)
	}
	for _, a := range []pb.ManageAction{add, edit, remove, test, testEdit} {
		do("本机终端", a, Form{Name: "sh", Type: "shell"})
	}
	do("服务类型不可修改", edit, Form{Name: "box", Type: "shell"})
	do("kubeconfig", add, Form{Name: "k", Type: "k8s"})
	do("不存在", edit, Form{Name: "nope", Type: "web", Target: "http://a"})
	do("不存在", remove, Form{Name: "nope"})

	for _, f := range []Form{
		{Type: "ssh", Target: greeter(t, "SSH-2.0-x\r\n"), Auth: authAsk}, {Type: "ssh", Target: "localhost:1", Auth: authPassword, Username: "a", Password: "b"},
		{Type: "web", Target: "http://127.0.0.1:1"}, {Type: "web", Target: "https://[::ffff:127.0.0.1]:1"}, {Type: "web", Target: "http://0.0.0.0:1"}, {Type: "web", Target: "http://169.254.169.254"},
		{Type: "mysql", Target: "127.0.0.1:1", Username: "a"}, {Type: "postgres", Target: "[::1]:1", Username: "a"}, {Type: "postgres", Target: "/tmp:5432", Username: "a"},
		{Type: "k8s", Kubeconfig: `{"contexts":[{"name":"x","context":{"cluster":"c"}}],"clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:1"}}]}`},
	} {
		f.Name = "x"
		do("集群所在主机", test, f)
	}
	do("", pb.ManageAction_MANAGE_ACTION_RESET_HOST_KEY, Form{Name: "box"})
	do("", remove, Form{Name: "box"})
	if root.Service("leaf", "box") != nil || len(leaf.ManagedServices()) != 1 {
		t.Error("not removed")
	}
	do("版本", 99, Form{Name: "box"})

	mu.Lock()
	const by = "root amy 1.2.3.4 "
	want := []string{by + "box terminal ssh host:22，账号 root", by + "box terminal ssh host:22，账号 root，允许的角色：ops", by + "box terminal ", by + "box terminal ssh host:22，账号 root，允许的角色：ops"}
	if got := strings.Join(logged, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("logged:\n%s", got)
	}
	mu.Unlock()

	// It can be withdrawn, and does not work the other way round.
	if err := leaf.SetAllowManage("root", false); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return !linkOf(root, "leaf").AllowManage })
	do("未授权", add, box)
	if _, err := leaf.Manage(context.Background(), "root", ServiceChange{Action: add, Form: box}); err == nil {
		t.Error("the accepting cluster was changed")
	}
	if err := root.SetAllowManage("leaf", true); err != ErrNotFound {
		t.Errorf("%v", err)
	}
}

func TestManageStatic(t *testing.T) {
	t.Parallel()
	rc := &config.Config{Name: "s", Listen: &config.Listener{Address: "127.0.0.1:0"}, Peers: []config.Peer{{Name: "a", Token: tok}}}
	s := start(t, rc)
	to := connect("s", rc.Listen.Address, tok)
	to.AllowManage = true
	a := start(t, &config.Config{Name: "a", Connect: []config.Connect{to}, Services: []config.Service{
		{Name: "fixed", Type: "ssh", Target: "h:22", Username: "u", Password: "p"},
	}})
	eventually(t, func() bool { return linkOf(s, "a").AllowManage })
	if svc := s.Service("a", "fixed"); !svc.HostKey || svc.Settings != nil {
		t.Errorf("%v", svc)
	}
	_, err := s.Manage(context.Background(), "a", ServiceChange{Action: pb.ManageAction_MANAGE_ACTION_REMOVE, Form: Form{Name: "fixed"}})
	if err == nil || !strings.Contains(err.Error(), "配置文件") {
		t.Errorf("%v", err)
	}
	if err := a.SetAllowManage("s", false); err != ErrStatic {
		t.Errorf("%v", err)
	}
	// An answer that never comes.
	l := s.link("a")
	l.manage = func(context.Context, *pb.ManageRequest) (*pb.ManageReply, error) { return nil, ErrNoAnswer }
	if _, err := s.Manage(context.Background(), "a", ServiceChange{}); err != ErrNoAnswer {
		t.Errorf("%v", err)
	}
}

// A cluster that does not know about limits must not be asked to keep them.
func TestLimitsNeedNewPeer(t *testing.T) {
	t.Parallel()
	root, leaf, to := pair(t)
	to.Token, _ = root.NewJoinToken()
	if _, err := leaf.Join(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	if err := leaf.AddService(config.Service{Name: "db", Type: "mysql", Target: "127.0.0.1:1", Username: "a"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return root.Service("leaf", "db") != nil })
	dial := func(deny access.Level) string {
		_, err := root.DialDatabase(context.Background(), "leaf", "db", deny)
		return err.Error() // there is no database
	}
	if err := dial(access.Delete); strings.Contains(err, "升级") {
		t.Errorf("new peer: %s", err)
	}
	old := proto.Clone(root.link("leaf").peer.Load()).(*pb.Register)
	old.Features = nil
	root.link("leaf").peer.Store(old)
	if err := dial(access.Delete); !strings.Contains(err, "升级") {
		t.Errorf("old peer: %s", err)
	}
	if err := dial(0); strings.Contains(err, "升级") {
		t.Errorf("old peer without limits: %s", err)
	}
}
